package panel

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"net/http"
	"strings"
	"sync"
	"time"
)

const (
	defaultMaxRetries       = 5
	defaultBaseBackoff      = 2 * time.Second
	defaultMaxBackoff       = 30 * time.Second
	defaultShutdownTimeout  = 10 * time.Second
	defaultPerAttemptTimout = 15 * time.Second
)

var (
	ErrTargetNotFound       = errors.New("NAS target not found")
	ErrUnregisterBeforeDel  = errors.New("unregister failed; target retained for retry or explicit force cleanup")
	ErrModelHealthFailed    = errors.New("local model status is failed; fix model before registering")
	ErrRegistrationCanceled = errors.New("registration superseded by newer generation")
	ErrManagerStopping      = errors.New("registration manager is stopping; new registration operations are rejected")
)

// RegistrationManager coordinates independent desired/current/generation state machines
// per NAS target with manager-owned worker lifecycles (decoupled from caller HTTP contexts),
// write-ahead orphan persistence, compensating DELETE on stale or unknown-outcome POST,
// per-target worker waiting on explicit unregister, and shutdown admission gating.
type RegistrationManager struct {
	store   *ConfigStore
	manager *ServiceManager
	nas     *NASClient
	pkgDir  string

	MaxRetries      int
	BaseBackoff     time.Duration
	MaxBackoff      time.Duration
	ShutdownTimeout time.Duration
	AttemptTimeout  time.Duration
	ExpectedVersion string

	lifeCtx    context.Context
	lifeCancel context.CancelFunc

	mu                sync.Mutex
	workers           map[string]*targetWorker // keyed by lower-cased normalized NAS URL
	targetOps         map[string]chan struct{} // per-target 1-buffered semaphore serializing remote ops
	shutdownCtx       context.Context          // non-nil while UnregisterAllBeforeStop is active
	permanentShutdown bool
	stopGateCount     int
	wg                sync.WaitGroup
}

type targetWorker struct {
	gen    int64
	cancel context.CancelFunc
	done   chan struct{}
}

func NewRegistrationManager(store *ConfigStore, manager *ServiceManager, nas *NASClient, pkgDir string) *RegistrationManager {
	if nas == nil {
		nas = NewNASClient()
	}
	lifeCtx, lifeCancel := context.WithCancel(context.Background())
	return &RegistrationManager{
		store:           store,
		manager:         manager,
		nas:             nas,
		pkgDir:          pkgDir,
		MaxRetries:      defaultMaxRetries,
		BaseBackoff:     defaultBaseBackoff,
		MaxBackoff:      defaultMaxBackoff,
		ShutdownTimeout: defaultShutdownTimeout,
		AttemptTimeout:  defaultPerAttemptTimout,
		lifeCtx:         lifeCtx,
		lifeCancel:      lifeCancel,
		workers:         make(map[string]*targetWorker),
		targetOps:       make(map[string]chan struct{}),
	}
}

// acquireTargetOp acquires per-target mutual exclusion for remote NAS reconciliation
// and orphan recovery operations, bounded by ctx so timeouts/shutdown never deadlock.
func (r *RegistrationManager) acquireTargetOp(ctx context.Context, nasURL string) (func(), error) {
	key := targetKey(nasURL)
	r.mu.Lock()
	sem, ok := r.targetOps[key]
	if !ok {
		sem = make(chan struct{}, 1)
		r.targetOps[key] = sem
	}
	r.mu.Unlock()

	select {
	case sem <- struct{}{}:
		var once sync.Once
		return func() {
			once.Do(func() { <-sem })
		}, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// BeginShutdown permanently stops accepting new registration/reconciliation operations.
// Cleanup and read-only queries remain permitted.
func (r *RegistrationManager) BeginShutdown() {
	r.mu.Lock()
	r.permanentShutdown = true
	r.mu.Unlock()
}

// AcquireStopGate temporarily blocks new registration operations during a service stop/restart
// window and returns a release function to re-open admission once the service stops.
func (r *RegistrationManager) AcquireStopGate() func() {
	r.mu.Lock()
	r.stopGateCount++
	r.mu.Unlock()
	var once sync.Once
	return func() {
		once.Do(func() {
			r.mu.Lock()
			if r.stopGateCount > 0 {
				r.stopGateCount--
			}
			r.mu.Unlock()
		})
	}
}

// IsStopping reports whether new registration operations are currently rejected.
func (r *RegistrationManager) IsStopping() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.isStoppingLocked()
}

func (r *RegistrationManager) isStoppingLocked() bool {
	return r.permanentShutdown || r.stopGateCount > 0
}

// ResolveManifest strictly loads manifest.json and enforces legacy identity & version checks.
func (r *RegistrationManager) ResolveManifest() (*Manifest, error) {
	m, err := LoadAndValidateManifest(r.pkgDir)
	if err != nil {
		return nil, err
	}
	if err := CheckLegacyIdentityConflict(m, r.store.LegacyIdentity()); err != nil {
		return nil, err
	}
	if err := CheckVersionMatch(m, r.ExpectedVersion); err != nil {
		return nil, err
	}
	return m, nil
}

// ManifestView returns UI-safe manifest metadata or the exact fail-closed validation error.
func (r *RegistrationManager) ManifestView() ManifestView {
	m, err := r.ResolveManifest()
	return ManifestStatusView(m, err)
}

func (r *RegistrationManager) buildPendingSnapshot(nasURL string, m *Manifest) (*RegistrationSnapshot, error) {
	normNAS, err := NormalizeHTTPURL(nasURL)
	if err != nil {
		return nil, err
	}
	snap := r.manager.Snapshot()
	advURL, err := NormalizeHTTPURL(snap.AdvertiseURL)
	if err != nil {
		return nil, ErrServiceURLReq
	}
	tok := strings.TrimSpace(r.manager.ActiveToken())
	if tok == "" {
		return nil, ErrServiceKeyReq
	}
	return &RegistrationSnapshot{
		NASURL:          normNAS,
		ServiceURL:      advURL,
		Token:           tok,
		ID:              m.ID,
		Name:            m.Name,
		Type:            m.Type,
		Version:         m.Version,
		ProtocolVersion: m.ProtocolVersion,
		Author:          m.Author,
		Description:     m.Description,
		Homepage:        m.Homepage,
		IconSHA256:      m.IconSHA256,
	}, nil
}

func targetKey(nasURL string) string {
	return strings.ToLower(strings.TrimRight(strings.TrimSpace(nasURL), "/"))
}

func (r *RegistrationManager) cancelWorkerLocked(key string) chan struct{} {
	if w, ok := r.workers[key]; ok {
		w.cancel()
		done := w.done
		delete(r.workers, key)
		return done
	}
	return nil
}

// CancelAllRetries cancels all active registration/retry workers across all NAS targets.
func (r *RegistrationManager) CancelAllRetries() {
	r.mu.Lock()
	for k, w := range r.workers {
		w.cancel()
		delete(r.workers, k)
	}
	r.mu.Unlock()
}

// waitTargetWorker cancels the active worker for nasURL and waits for it to finish
// (including any compensating DELETE and orphan persistence) within ctx.
func (r *RegistrationManager) waitTargetWorker(ctx context.Context, nasURL string) error {
	key := targetKey(nasURL)
	r.mu.Lock()
	done := r.cancelWorkerLocked(key)
	r.mu.Unlock()
	if done == nil {
		return nil
	}
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Wait blocks until all active reconciliation workers (and their compensations) have exited.
func (r *RegistrationManager) Wait() {
	r.wg.Wait()
}

func (r *RegistrationManager) setShutdownCtx(ctx context.Context) {
	r.mu.Lock()
	r.shutdownCtx = ctx
	r.mu.Unlock()
}

func (r *RegistrationManager) compensationContext() (context.Context, context.CancelFunc) {
	r.mu.Lock()
	sCtx := r.shutdownCtx
	r.mu.Unlock()
	if sCtx != nil {
		return context.WithTimeout(sCtx, r.attemptTimeout())
	}
	return context.WithTimeout(context.Background(), r.attemptTimeout())
}

// AddAndRegister adds (or updates) a NAS target and executes generation-guarded registration.
// The registration worker runs under manager lifecycle context, NOT caller HTTP ctx,
// so caller disconnect cannot abort an in-flight POST and leave untracked remote state.
func (r *RegistrationManager) AddAndRegister(ctx context.Context, name, rawNASURL string) error {
	if r.IsStopping() {
		return ErrManagerStopping
	}
	nasURL, err := NormalizeHTTPURL(rawNASURL)
	if err != nil {
		return err
	}
	m, err := r.ResolveManifest()
	if err != nil {
		return err
	}
	pending, err := r.buildPendingSnapshot(nasURL, m)
	if err != nil {
		return err
	}

	var gen int64
	_, err = r.store.Update(func(c *Config) error {
		if r.IsStopping() {
			return ErrManagerStopping
		}
		idx := findTargetIndexByURL(c.NASTargets, nasURL)
		if idx < 0 {
			gen = 1
			c.NASTargets = append(c.NASTargets, NASTarget{
				Name:                       strings.TrimSpace(name),
				URL:                        nasURL,
				AutoRestore:                true,
				LegacyConfirmationRequired: false,
				DesiredState:               DesiredRegistered,
				CurrentState:               CurrentRegistering,
				Generation:                 gen,
				PendingSnapshot:            pending.Clone(),
				RetryAttempt:               0,
				NextRetryAt:                "",
				LastError:                  "",
			})
			return nil
		}
		t := &c.NASTargets[idx]
		if strings.TrimSpace(name) != "" {
			t.Name = strings.TrimSpace(name)
		}
		// Write-ahead preserve any prior in-flight PendingSnapshot if its binding differs.
		if t.PendingSnapshot != nil && !t.PendingSnapshot.SameBinding(pending) {
			appendOrphanCandidate(t, t.Generation, t.PendingSnapshot, "superseded before completion")
		}
		t.Generation++
		gen = t.Generation
		t.AutoRestore = true
		t.LegacyConfirmationRequired = false
		t.DesiredState = DesiredRegistered
		t.CurrentState = CurrentRegistering
		t.PendingSnapshot = pending.Clone()
		t.RetryAttempt = 0
		t.NextRetryAt = ""
		t.LastError = ""
		return nil
	})
	if err != nil {
		return err
	}

	return r.executeAndSchedule(ctx, nasURL, gen, m)
}

// RegisterTarget registers (or restores a legacy target) at index idx.
func (r *RegistrationManager) RegisterTarget(ctx context.Context, idx int) error {
	if r.IsStopping() {
		return ErrManagerStopping
	}
	m, err := r.ResolveManifest()
	if err != nil {
		return err
	}

	curCfg := r.store.Get()
	if idx < 0 || idx >= len(curCfg.NASTargets) {
		return ErrTargetNotFound
	}
	nasURL := curCfg.NASTargets[idx].URL
	pending, err := r.buildPendingSnapshot(nasURL, m)
	if err != nil {
		return err
	}

	var gen int64
	_, err = r.store.Update(func(c *Config) error {
		if r.IsStopping() {
			return ErrManagerStopping
		}
		curIdx := findTargetIndexByURL(c.NASTargets, nasURL)
		if curIdx < 0 {
			return ErrTargetNotFound
		}
		t := &c.NASTargets[curIdx]
		if t.PendingSnapshot != nil && !t.PendingSnapshot.SameBinding(pending) {
			appendOrphanCandidate(t, t.Generation, t.PendingSnapshot, "superseded before completion")
		}
		t.Generation++
		gen = t.Generation
		t.AutoRestore = true
		t.LegacyConfirmationRequired = false
		t.DesiredState = DesiredRegistered
		t.CurrentState = CurrentRegistering
		t.PendingSnapshot = pending.Clone()
		t.RetryAttempt = 0
		t.NextRetryAt = ""
		t.LastError = ""
		return nil
	})
	if err != nil {
		return err
	}

	return r.executeAndSchedule(ctx, nasURL, gen, m)
}

// UnregisterTarget explicitly unregisters target idx:
//  1. Disables auto_restore, promotes any in-flight PendingSnapshot to OrphanSnapshots (WAL),
//     and increments generation;
//  2. Cancels and WAITS for the target's active worker to finish (within ctx);
//  3. Re-reads latest active/pending/orphan snapshots AFTER worker exit;
//  4. Sends DELETE for active_snapshot AND cleans up all orphan snapshots;
//  5. Returns nil ONLY when worker exited and ALL active + orphan cleanups succeeded.
func (r *RegistrationManager) UnregisterTarget(ctx context.Context, idx int) error {
	var nasURL string
	var gen int64

	_, err := r.store.Update(func(c *Config) error {
		if idx < 0 || idx >= len(c.NASTargets) {
			return ErrTargetNotFound
		}
		t := &c.NASTargets[idx]
		nasURL = t.URL
		// Write-ahead persist any in-flight PendingSnapshot into OrphanSnapshots BEFORE cancelling worker!
		if t.PendingSnapshot != nil {
			appendOrphanCandidate(t, t.Generation, t.PendingSnapshot, "explicit unregister while registration in flight")
			t.PendingSnapshot = nil
		}
		t.Generation++
		gen = t.Generation
		t.AutoRestore = false
		t.LegacyConfirmationRequired = false
		t.DesiredState = DesiredUnregistered
		t.RetryAttempt = 0
		t.NextRetryAt = ""
		t.LastError = ""
		t.CurrentState = CurrentUnregistering
		return nil
	})
	if err != nil {
		return err
	}

	// Step 2: Cancel and WAIT for this target's active worker to finish compensation before proceeding!
	if waitErr := r.waitTargetWorker(ctx, nasURL); waitErr != nil {
		unfinErr := fmt.Errorf("注销未完成：等待在途注册 Worker 退出超时（已保留目标与快照）: %w", waitErr)
		r.recordUnregisterFailure(nasURL, gen, unfinErr)
		return unfinErr
	}

	// Step 2b: Acquire per-target mutual exclusion so no concurrent startup orphan recovery
	// or lingering superseded worker compensation can interleave with explicit unregister.
	releaseOp, opErr := r.acquireTargetOp(ctx, nasURL)
	if opErr != nil {
		unfinErr := fmt.Errorf("注销未完成：等待目标操作互斥锁超时（已保留目标与快照）: %w", opErr)
		r.recordUnregisterFailure(nasURL, gen, unfinErr)
		return unfinErr
	}
	defer releaseOp()

	// Step 3: Re-read latest snapshots AFTER the worker has completely exited.
	curCfg := r.store.Get()
	curIdx := findTargetIndexByURL(curCfg.NASTargets, nasURL)
	if curIdx < 0 {
		return nil
	}
	t := curCfg.NASTargets[curIdx]
	var snapToDelete *RegistrationSnapshot
	if t.ActiveSnapshot != nil {
		snapToDelete = t.ActiveSnapshot.Clone()
	} else if t.Registered || t.LegacyRegistered {
		m, mErr := r.ResolveManifest()
		if mErr != nil {
			r.recordUnregisterFailure(nasURL, gen, mErr)
			return mErr
		}
		fallbackSnap, fErr := r.buildPendingSnapshot(nasURL, m)
		if fErr != nil {
			r.recordUnregisterFailure(nasURL, gen, fErr)
			return fErr
		}
		snapToDelete = fallbackSnap
		_, _ = r.store.Update(func(c *Config) error {
			i := findTargetIndexByURL(c.NASTargets, nasURL)
			if i >= 0 && c.NASTargets[i].Generation == gen && c.NASTargets[i].ActiveSnapshot == nil {
				c.NASTargets[i].ActiveSnapshot = snapToDelete.Clone()
			}
			return nil
		})
	}

	// Step 4: Execute DELETE for active_snapshot (if any) AND clean up ALL orphan snapshots.
	if snapToDelete != nil {
		attemptCtx, cancel := context.WithTimeout(ctx, r.attemptTimeout())
		delErr := r.nas.Unregister(attemptCtx, snapToDelete.NASURL, snapToDelete.ToRegisterRequest(""))
		cancel()
		if delErr != nil && !isNotFoundError(delErr) {
			r.recordUnregisterFailure(nasURL, gen, delErr)
			return delErr
		}
		r.clearActiveAfterDelete(nasURL, gen)
	}

	if orphanErr := r.cleanupOrphansByURLLocked(ctx, nasURL, false); orphanErr != nil {
		return orphanErr
	}

	// Step 5: Verify no residual snapshots remain before declaring clean unregistered state.
	verifyCfg := r.store.Get()
	if vi := findTargetIndexByURL(verifyCfg.NASTargets, nasURL); vi >= 0 {
		vt := verifyCfg.NASTargets[vi]
		if vt.ActiveSnapshot != nil || len(vt.OrphanSnapshots) > 0 || vt.PendingSnapshot != nil {
			remErr := errors.New("注销未完成：仍有未清理的远端快照残留")
			r.recordUnregisterFailure(nasURL, gen, remErr)
			return remErr
		}
	}

	r.finalizeUnregisteredIfClean(nasURL, gen)
	return nil
}

// CleanupOrphans attempts compensating DELETE for all non-active persisted orphan snapshots on target idx.
func (r *RegistrationManager) CleanupOrphans(ctx context.Context, idx int) error {
	cfg := r.store.Get()
	if idx < 0 || idx >= len(cfg.NASTargets) {
		return ErrTargetNotFound
	}
	nasURL := cfg.NASTargets[idx].URL
	gen := cfg.NASTargets[idx].Generation
	if err := r.cleanupOrphansByURL(ctx, nasURL, false); err != nil {
		return err
	}
	r.finalizeUnregisteredIfClean(nasURL, gen)
	return nil
}

// RecoverPendingCleanups attempts to clean up stale persisted orphan snapshots across all targets
// (for example, after a panel restart following a timed-out shutdown).
// For targets with desired_state=registered, any orphan whose binding matches the current active,
// pending, or desired binding is NOT directly deleted here; instead, reconcileOnce() removes the
// matching orphan only after confirming the active binding on the NAS.
func (r *RegistrationManager) RecoverPendingCleanups(ctx context.Context) error {
	cfg := r.store.Get()
	var errs []string
	for _, t := range cfg.NASTargets {
		if len(t.OrphanSnapshots) == 0 {
			continue
		}
		if err := r.cleanupOrphansByURL(ctx, t.URL, true); err != nil {
			errs = append(errs, fmt.Sprintf("%s: %v", t.URL, err))
			continue
		}
		r.finalizeUnregisteredIfClean(t.URL, t.Generation)
	}
	if len(errs) > 0 {
		return errors.New("pending orphan cleanup incomplete: " + strings.Join(errs, "; "))
	}
	return nil
}

func (r *RegistrationManager) cleanupOrphansByURL(ctx context.Context, nasURL string, skipSameDesiredBinding bool) error {
	releaseOp, err := r.acquireTargetOp(ctx, nasURL)
	if err != nil {
		return err
	}
	defer releaseOp()
	return r.cleanupOrphansByURLLocked(ctx, nasURL, skipSameDesiredBinding)
}

func (r *RegistrationManager) cleanupOrphansByURLLocked(ctx context.Context, nasURL string, skipSameDesiredBinding bool) error {
	cfg := r.store.Get()
	idx := findTargetIndexByURL(cfg.NASTargets, nasURL)
	if idx < 0 || len(cfg.NASTargets[idx].OrphanSnapshots) == 0 {
		return nil
	}
	target := cfg.NASTargets[idx]
	activeSnap := target.ActiveSnapshot.Clone()
	pendingSnap := target.PendingSnapshot.Clone()

	var desiredSnap *RegistrationSnapshot
	if skipSameDesiredBinding && target.DesiredState == DesiredRegistered {
		if m, mErr := r.ResolveManifest(); mErr == nil {
			if p, pErr := r.buildPendingSnapshot(target.URL, m); pErr == nil {
				desiredSnap = p
			}
		}
	}

	var (
		toDelete      []OrphanSnapshot
		alreadyActive []OrphanSnapshot
	)
	for _, o := range target.OrphanSnapshots {
		if o.Snapshot == nil {
			continue
		}
		// Never send DELETE for a binding already confirmed as ActiveSnapshot.
		if activeSnap != nil && o.Snapshot.SameBinding(activeSnap) {
			alreadyActive = append(alreadyActive, o)
			continue
		}
		// During startup recovery, if intent is still registered and the orphan matches the
		// pending or desired binding, defer removal to reconcileOnce() after POST confirms active.
		if skipSameDesiredBinding && target.DesiredState == DesiredRegistered {
			if (pendingSnap != nil && o.Snapshot.SameBinding(pendingSnap)) ||
				(desiredSnap != nil && o.Snapshot.SameBinding(desiredSnap)) {
				continue
			}
		}
		toDelete = append(toDelete, o)
	}

	if len(toDelete) == 0 && len(alreadyActive) == 0 {
		return nil
	}

	var remaining []OrphanSnapshot
	var firstErr error
	now := time.Now().Format(time.RFC3339)

	for _, o := range toDelete {
		attemptCtx, cancel := context.WithTimeout(ctx, r.attemptTimeout())
		err := r.nas.Unregister(attemptCtx, o.Snapshot.NASURL, o.Snapshot.ToRegisterRequest(""))
		cancel()
		if err != nil && !isNotFoundError(err) {
			cp := o.Clone()
			cp.LastError = formatNASError(err)
			remaining = append(remaining, cp)
			if firstErr == nil {
				firstErr = err
			}
		}
	}

	_, _ = r.store.Update(func(c *Config) error {
		i := findTargetIndexByURL(c.NASTargets, nasURL)
		if i < 0 {
			return nil
		}
		t := &c.NASTargets[i]
		// Only remove orphans we actually attempted/deleted or verified already active;
		// preserve deferred same-binding orphans and any newer orphans appended concurrently.
		var kept []OrphanSnapshot
		for _, cur := range t.OrphanSnapshots {
			handled := false
			for _, att := range toDelete {
				if cur.Generation == att.Generation && cur.Snapshot.SameBinding(att.Snapshot) {
					handled = true
					break
				}
			}
			if !handled {
				for _, act := range alreadyActive {
					if cur.Generation == act.Generation && cur.Snapshot.SameBinding(act.Snapshot) {
						handled = true
						break
					}
				}
			}
			if !handled {
				kept = append(kept, cur)
			}
		}
		for _, rem := range remaining {
			kept = append(kept, rem)
		}
		t.OrphanSnapshots = kept
		t.LastSync = now
		if len(remaining) > 0 {
			t.CurrentState = CurrentUnknown
			t.LastError = fmt.Sprintf("残留远端快照清理未完成（剩余 %d 项）: %s", len(remaining), remaining[0].LastError)
		} else if len(kept) == 0 && t.ActiveSnapshot == nil && t.PendingSnapshot == nil && !t.Registered && !t.LegacyRegistered {
			t.CurrentState = CurrentUnregistered
			t.LastError = ""
		} else if len(kept) > 0 && t.ActiveSnapshot == nil && t.CurrentState == CurrentUnregistered {
			t.CurrentState = CurrentUnknown
		}
		return nil
	})
	return firstErr
}

// DeleteTarget removes a NAS target.
// Unless force=true, targets with active_snapshot / pending_snapshot / registered / legacy_registered / orphan_snapshots
// MUST unregister cleanly first; if unregister fails, the target and snapshots are RETAINED.
func (r *RegistrationManager) DeleteTarget(ctx context.Context, idx int, force bool) error {
	cfg := r.store.Get()
	if idx < 0 || idx >= len(cfg.NASTargets) {
		return ErrTargetNotFound
	}
	target := cfg.NASTargets[idx]
	nasURL := target.URL

	needsUnreg := target.ActiveSnapshot != nil || target.PendingSnapshot != nil || target.Registered || target.LegacyRegistered || len(target.OrphanSnapshots) > 0
	if needsUnreg && !force {
		if err := r.UnregisterTarget(ctx, idx); err != nil {
			return fmt.Errorf("%w: %v", ErrUnregisterBeforeDel, err)
		}
	}

	_ = r.waitTargetWorker(ctx, nasURL)

	_, err := r.store.Update(func(c *Config) error {
		curIdx := findTargetIndexByURL(c.NASTargets, nasURL)
		if curIdx < 0 {
			return nil
		}
		t := c.NASTargets[curIdx]
		if !force && (t.ActiveSnapshot != nil || t.PendingSnapshot != nil || t.Registered || t.LegacyRegistered || len(t.OrphanSnapshots) > 0) {
			return ErrUnregisterBeforeDel
		}
		c.NASTargets = append(c.NASTargets[:curIdx], c.NASTargets[curIdx+1:]...)
		return nil
	})
	return err
}

// MarkPendingConfigChange increments generation and records pending snapshots for confirmed
// auto_restore targets WITHOUT sending any NAS POST/DELETE requests.
func (r *RegistrationManager) MarkPendingConfigChange() {
	if r.IsStopping() {
		return
	}
	m, mErr := r.ResolveManifest()
	cfg := r.store.Get()
	now := time.Now().Format(time.RFC3339)

	for _, t := range cfg.NASTargets {
		if !t.AutoRestore || t.LegacyConfirmationRequired || t.DesiredState != DesiredRegistered {
			continue
		}
		nasURL := t.URL
		var pending *RegistrationSnapshot
		if mErr == nil {
			if p, pErr := r.buildPendingSnapshot(nasURL, m); pErr == nil {
				pending = p
			}
		}

		r.mu.Lock()
		if r.isStoppingLocked() {
			r.mu.Unlock()
			return
		}
		r.cancelWorkerLocked(targetKey(nasURL))
		r.mu.Unlock()

		_, _ = r.store.Update(func(c *Config) error {
			i := findTargetIndexByURL(c.NASTargets, nasURL)
			if i < 0 {
				return nil
			}
			cur := &c.NASTargets[i]
			if !cur.AutoRestore || cur.LegacyConfirmationRequired || cur.DesiredState != DesiredRegistered {
				return nil
			}
			cur.Generation++
			if pending != nil {
				cur.PendingSnapshot = pending.Clone()
			}
			cur.CurrentState = CurrentUnknown
			cur.RetryAttempt = 0
			cur.NextRetryAt = ""
			cur.LastSync = now
			if mErr != nil {
				cur.LastError = mErr.Error()
			} else {
				cur.LastError = ""
			}
			return nil
		})
	}
}

// OnConfigOrManifestChanged increments generation and reconciles (old DELETE -> new POST)
// for confirmed auto_restore targets whose binding tuple changed.
// Rejected silently when registration manager is stopping.
func (r *RegistrationManager) OnConfigOrManifestChanged() {
	if r.IsStopping() {
		return
	}
	m, err := r.ResolveManifest()
	if err != nil {
		r.markAutoRestoreTargetsManifestError(err)
		return
	}
	cfg := r.store.Get()
	for _, t := range cfg.NASTargets {
		if r.IsStopping() {
			return
		}
		if !t.AutoRestore || t.LegacyConfirmationRequired || t.DesiredState != DesiredRegistered {
			continue
		}
		pending, pErr := r.buildPendingSnapshot(t.URL, m)
		if pErr != nil {
			continue
		}
		if t.ActiveSnapshot != nil && t.ActiveSnapshot.SameBinding(pending) &&
			len(t.OrphanSnapshots) == 0 && t.CurrentState == CurrentRegistered && t.AppliedGeneration == t.Generation {
			continue
		}
		if t.PendingSnapshot != nil && t.PendingSnapshot.SameBinding(pending) && r.hasActiveWorker(t.URL, t.Generation) {
			continue
		}
		var gen int64
		nasURL := t.URL
		_, uErr := r.store.Update(func(c *Config) error {
			if r.IsStopping() {
				return ErrManagerStopping
			}
			i := findTargetIndexByURL(c.NASTargets, nasURL)
			if i < 0 {
				return nil
			}
			cur := &c.NASTargets[i]
			if !cur.AutoRestore || cur.LegacyConfirmationRequired || cur.DesiredState != DesiredRegistered {
				return nil
			}
			if cur.PendingSnapshot != nil && !cur.PendingSnapshot.SameBinding(pending) {
				appendOrphanCandidate(cur, cur.Generation, cur.PendingSnapshot, "superseded by config change")
			}
			cur.Generation++
			gen = cur.Generation
			cur.PendingSnapshot = pending.Clone()
			cur.CurrentState = CurrentRegistering
			cur.RetryAttempt = 0
			cur.NextRetryAt = ""
			cur.LastError = ""
			return nil
		})
		if uErr == nil && gen > 0 {
			_ = r.launchWorker(nasURL, gen, m)
		}
	}
}

// OnServiceStarted reconciles ONLY confirmed auto_restore targets (never legacy unconfirmed targets),
// and cleans up any persisted orphan snapshots from prior incomplete shutdowns.
func (r *RegistrationManager) OnServiceStarted() {
	if r.IsStopping() {
		return
	}
	// Trigger best-effort recovery of any persisted orphan snapshots on unregistered targets too.
	cfg := r.store.Get()
	for _, t := range cfg.NASTargets {
		if t.DesiredState == DesiredUnregistered && len(t.OrphanSnapshots) > 0 && !r.IsStopping() {
			nasURL := t.URL
			gen := t.Generation
			r.mu.Lock()
			if r.isStoppingLocked() {
				r.mu.Unlock()
				return
			}
			r.wg.Add(1)
			r.mu.Unlock()
			go func() {
				defer r.wg.Done()
				if err := r.cleanupOrphansByURL(r.lifeCtx, nasURL, true); err == nil {
					r.finalizeUnregisteredIfClean(nasURL, gen)
				}
			}()
		}
	}
	r.OnConfigOrManifestChanged()
}

// UnregisterAllBeforeStop:
//  1. Blocks all new registration/reconciliation operations for the duration of stop;
//  2. Write-ahead persists every in-flight PendingSnapshot into OrphanSnapshots BEFORE cancelling workers,
//     ensuring unified timeout or sudden exit NEVER loses a recoverable cleanup snapshot;
//  3. Advances generation, cancels active workers, and waits (bounded by unified timeout) for workers to exit;
//  4. Re-reads config AFTER workers exit to capture all active and orphan snapshots;
//  5. Concurrently unregisters all active and orphan snapshots under the SAME unified timeout.
//
// Preserves auto_restore so confirmed targets can automatically recover on next start.
func (r *RegistrationManager) UnregisterAllBeforeStop(parentCtx context.Context) error {
	releaseGate := r.AcquireStopGate()
	defer releaseGate()

	timeout := r.ShutdownTimeout
	if timeout <= 0 {
		timeout = defaultShutdownTimeout
	}
	ctx, cancel := context.WithTimeout(parentCtx, timeout)
	defer cancel()

	// Bind worker compensating DELETE calls to the unified shutdown timeout.
	r.setShutdownCtx(ctx)
	defer r.setShutdownCtx(nil)

	// Step 1 (WAL): Persist any in-flight PendingSnapshot into OrphanSnapshots BEFORE cancelling workers!
	// Even if unified timeout fires before worker compensation completes, the snapshot is safely on disk
	// so panel restart can recover and finish unregistration.
	_, _ = r.store.Update(func(c *Config) error {
		for i := range c.NASTargets {
			t := &c.NASTargets[i]
			if t.PendingSnapshot != nil {
				appendOrphanCandidate(t, t.Generation, t.PendingSnapshot, "shutdown while registration in flight")
				t.PendingSnapshot = nil
			}
			if t.ActiveSnapshot != nil || len(t.OrphanSnapshots) > 0 ||
				t.CurrentState == CurrentRegistering || t.CurrentState == CurrentRetryWait {
				t.Generation++
				t.RetryAttempt = 0
				t.NextRetryAt = ""
			}
		}
		return nil
	})
	r.CancelAllRetries()

	// Step 2: Wait for all active workers (including in-flight POST compensations) within unified timeout.
	workersDone := make(chan struct{})
	go func() {
		r.wg.Wait()
		close(workersDone)
	}()
	workersTimedOut := false
	select {
	case <-workersDone:
	case <-ctx.Done():
		workersTimedOut = true
	}

	// Step 3: Re-read config AFTER workers exit (or timeout) to capture all active and orphan snapshots!
	cfg := r.store.Get()
	type item struct {
		nasURL  string
		gen     int64
		snap    *RegistrationSnapshot
		orphans []OrphanSnapshot
	}
	var pending []item
	for _, t := range cfg.NASTargets {
		if t.ActiveSnapshot == nil && len(t.OrphanSnapshots) == 0 {
			continue
		}
		var gen int64
		nasURL := t.URL
		snap := t.ActiveSnapshot.Clone()
		orphans := t.Clone().OrphanSnapshots
		_, _ = r.store.Update(func(c *Config) error {
			i := findTargetIndexByURL(c.NASTargets, nasURL)
			if i < 0 {
				return nil
			}
			c.NASTargets[i].Generation++
			gen = c.NASTargets[i].Generation
			c.NASTargets[i].CurrentState = CurrentUnregistering
			c.NASTargets[i].RetryAttempt = 0
			c.NASTargets[i].NextRetryAt = ""
			return nil
		})
		if gen > 0 {
			pending = append(pending, item{nasURL: nasURL, gen: gen, snap: snap, orphans: orphans})
		}
	}

	var (
		wg    sync.WaitGroup
		errMu sync.Mutex
		errs  []string
	)
	if workersTimedOut {
		errs = append(errs, "timed out waiting for active registration workers to complete compensation")
	}

	for _, it := range pending {
		wg.Add(1)
		go func(it item) {
			defer wg.Done()
			releaseOp, opErr := r.acquireTargetOp(ctx, it.nasURL)
			if opErr != nil {
				r.recordUnregisterFailure(it.nasURL, it.gen, opErr)
				errMu.Lock()
				errs = append(errs, fmt.Sprintf("%s: %v", it.nasURL, opErr))
				errMu.Unlock()
				return
			}
			defer releaseOp()

			if it.snap != nil {
				err := r.nas.Unregister(ctx, it.snap.NASURL, it.snap.ToRegisterRequest(""))
				if err != nil && !isNotFoundError(err) {
					r.recordUnregisterFailure(it.nasURL, it.gen, err)
					errMu.Lock()
					errs = append(errs, fmt.Sprintf("%s: %v", it.nasURL, err))
					errMu.Unlock()
					return
				}
				r.clearActiveAfterDelete(it.nasURL, it.gen)
			}
			if len(it.orphans) > 0 {
				if oErr := r.cleanupOrphansByURLLocked(ctx, it.nasURL, false); oErr != nil {
					errMu.Lock()
					errs = append(errs, fmt.Sprintf("%s(orphans): %v", it.nasURL, oErr))
					errMu.Unlock()
					return
				}
			}
			r.finalizeUnregisteredIfClean(it.nasURL, it.gen)
		}(it)
	}
	wg.Wait()

	if len(errs) > 0 {
		return errors.New("shutdown unregister incomplete: " + strings.Join(errs, "; "))
	}
	return nil
}

// executeAndSchedule spawns the worker under manager lifecycle context (NOT callerCtx)
// and waits for the first attempt's result or callerCtx cancellation.
// If callerCtx cancels, the worker continues running to completion/compensation so no remote registration leaks.
func (r *RegistrationManager) executeAndSchedule(callerCtx context.Context, nasURL string, gen int64, m *Manifest) error {
	firstDone := make(chan error, 1)
	if err := r.startWorker(nasURL, gen, m, firstDone); err != nil {
		return err
	}
	select {
	case err := <-firstDone:
		return err
	case <-callerCtx.Done():
		return callerCtx.Err()
	}
}

func (r *RegistrationManager) launchWorker(nasURL string, gen int64, m *Manifest) error {
	return r.startWorker(nasURL, gen, m, nil)
}

func (r *RegistrationManager) startWorker(nasURL string, gen int64, m *Manifest, firstDone chan<- error) error {
	key := targetKey(nasURL)

	r.mu.Lock()
	if r.isStoppingLocked() {
		r.mu.Unlock()
		return ErrManagerStopping
	}
	r.cancelWorkerLocked(key)
	workerCtx, cancel := context.WithCancel(r.lifeCtx)
	done := make(chan struct{})
	r.workers[key] = &targetWorker{gen: gen, cancel: cancel, done: done}
	r.wg.Add(1)
	r.mu.Unlock()

	go func() {
		defer r.wg.Done()
		defer close(done)
		defer r.cleanupWorker(key, gen)

		err, retryable := r.reconcileOnce(workerCtx, nasURL, gen, m)
		if firstDone != nil {
			firstDone <- err
		}
		if err != nil && retryable && r.isCurrentGeneration(nasURL, gen) && !r.IsStopping() {
			r.retryLoop(workerCtx, nasURL, gen, m)
		}
	}()
	return nil
}

func (r *RegistrationManager) cleanupWorker(key string, gen int64) {
	r.mu.Lock()
	if w, ok := r.workers[key]; ok && w.gen == gen {
		w.cancel()
		delete(r.workers, key)
	}
	r.mu.Unlock()
}

func (r *RegistrationManager) hasActiveWorker(nasURL string, gen int64) bool {
	key := targetKey(nasURL)
	r.mu.Lock()
	defer r.mu.Unlock()
	w, ok := r.workers[key]
	return ok && w.gen == gen
}

func (r *RegistrationManager) retryLoop(ctx context.Context, nasURL string, gen int64, m *Manifest) {
	maxRetries := r.MaxRetries
	if maxRetries <= 0 {
		maxRetries = defaultMaxRetries
	}
	for {
		attempt := r.currentRetryAttempt(nasURL, gen)
		if attempt < 0 || attempt >= maxRetries {
			// Retries exhausted: if pending snapshot had an unknown remote outcome, ensure it is
			// persisted as an orphan candidate rather than claiming clean unregistered state.
			r.persistPendingAsOrphanOnExhaustion(nasURL, gen)
			return
		}
		delay := r.computeBackoff(attempt)
		nextAt := time.Now().Add(delay).Format(time.RFC3339)

		stillCurrent := r.updateTargetForGeneration(nasURL, gen, func(t *NASTarget) {
			t.CurrentState = CurrentRetryWait
			t.RetryAttempt = attempt + 1
			t.NextRetryAt = nextAt
		})
		if !stillCurrent {
			return
		}

		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}

		if !r.isCurrentGeneration(nasURL, gen) || r.IsStopping() {
			return
		}
		err, retryable := r.reconcileOnce(ctx, nasURL, gen, m)
		if err == nil || !retryable {
			return
		}
	}
}

func (r *RegistrationManager) persistPendingAsOrphanOnExhaustion(nasURL string, gen int64) {
	_, _ = r.store.Update(func(c *Config) error {
		idx := findTargetIndexByURL(c.NASTargets, nasURL)
		if idx < 0 || c.NASTargets[idx].Generation != gen {
			return nil
		}
		t := &c.NASTargets[idx]
		if t.PendingSnapshot != nil && t.CurrentState != CurrentRegistered {
			appendOrphanCandidate(t, gen, t.PendingSnapshot, "retries exhausted with unknown remote outcome")
			t.CurrentState = CurrentUnknown
			t.NextRetryAt = ""
		}
		return nil
	})
}

// isLocalPreFlightError returns true only when Register failed locally before dispatching HTTP.
func isLocalPreFlightError(err error) bool {
	return errors.Is(err, ErrInvalidNASURL) ||
		errors.Is(err, ErrInvalidAppID) ||
		errors.Is(err, ErrInvalidAppName) ||
		errors.Is(err, ErrServiceURLReq) ||
		errors.Is(err, ErrServiceKeyReq) ||
		errors.Is(err, ErrVersionRequired) ||
		errors.Is(err, ErrTypeRequired) ||
		errors.Is(err, ErrProtoRequired)
}

// isUnknownRemoteOutcome reports errors where the NAS may have applied POST even though
// the client did not receive a clean 2xx response.
func isUnknownRemoteOutcome(err error) bool {
	if err == nil || isLocalPreFlightError(err) {
		return false
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	var nasErr *NASError
	if errors.As(err, &nasErr) {
		if nasErr.Network {
			return true
		}
		switch nasErr.StatusCode {
		case http.StatusRequestTimeout, http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout:
			return true
		}
		return false
	}
	return true
}

// reconcileOnce executes one generation-checked reconciliation pass:
//  1. Cleans up any persisted orphan snapshots (whose binding differs from pending) and deletes old active_snapshot;
//     if old DELETE fails, keeps active_snapshot and NEVER sends new POST.
//  2. Dispatches POST under workerCtx (never caller HTTP ctx).
//  3. If generation changed after POST dispatch -> ALWAYS compensates with DELETE(pending) and clears/updates orphan;
//  4. If generation unchanged and POST returned unknown remote outcome -> keeps CurrentUnknown + orphan candidate
//     (never falsely marks unregistered) while retrying or waiting for operator cleanup.
func (r *RegistrationManager) reconcileOnce(ctx context.Context, nasURL string, gen int64, m *Manifest) (error, bool) {
	releaseOp, opErr := r.acquireTargetOp(ctx, nasURL)
	if opErr != nil {
		if !r.isCurrentGeneration(nasURL, gen) {
			return ErrRegistrationCanceled, false
		}
		return opErr, false
	}
	defer releaseOp()

	cfg := r.store.Get()
	idx := findTargetIndexByURL(cfg.NASTargets, nasURL)
	if idx < 0 {
		return ErrRegistrationCanceled, false
	}
	t := cfg.NASTargets[idx]
	if t.Generation != gen || t.DesiredState != DesiredRegistered {
		return ErrRegistrationCanceled, false
	}
	if t.PendingSnapshot == nil {
		return nil, false
	}
	pending := t.PendingSnapshot.Clone()
	active := t.ActiveSnapshot.Clone()

	// Step 1a: Clean any persisted orphan snapshots with different binding before registering new binding.
	if len(t.OrphanSnapshots) > 0 {
		for _, o := range t.OrphanSnapshots {
			if o.Snapshot == nil || o.Snapshot.SameBinding(pending) {
				continue
			}
			if !r.isCurrentGeneration(nasURL, gen) {
				return ErrRegistrationCanceled, false
			}
			delCtx, cancelDel := context.WithTimeout(ctx, r.attemptTimeout())
			oErr := r.nas.Unregister(delCtx, o.Snapshot.NASURL, o.Snapshot.ToRegisterRequest(""))
			cancelDel()
			if oErr != nil && !isNotFoundError(oErr) {
				retryable, _ := ClassifyRetry(oErr)
				r.updateTargetForGeneration(nasURL, gen, func(cur *NASTarget) {
					cur.LastSync = time.Now().Format(time.RFC3339)
					cur.LastError = "orphan snapshot cleanup failed before register: " + formatNASError(oErr)
					cur.CurrentState = CurrentUnknown
				})
				return oErr, retryable
			}
			r.removeOrphanBinding(nasURL, o.Snapshot)
		}
	}

	// Step 1b: If there is an existing active_snapshot with different binding, DELETE old first.
	if active != nil && !active.SameBinding(pending) {
		if !r.updateTargetForGeneration(nasURL, gen, func(cur *NASTarget) {
			cur.CurrentState = CurrentUnregistering
			cur.NextRetryAt = ""
		}) {
			return ErrRegistrationCanceled, false
		}
		delCtx, cancelDel := context.WithTimeout(ctx, r.attemptTimeout())
		delErr := r.nas.Unregister(delCtx, active.NASURL, active.ToRegisterRequest(""))
		cancelDel()
		if delErr != nil && !isNotFoundError(delErr) {
			retryable, _ := ClassifyRetry(delErr)
			r.updateTargetForGeneration(nasURL, gen, func(cur *NASTarget) {
				cur.LastSync = time.Now().Format(time.RFC3339)
				cur.LastError = "old snapshot unregister failed: " + formatNASError(delErr)
				cur.CurrentState = CurrentUnknown
			})
			return delErr, retryable
		}
		if !r.updateTargetForGeneration(nasURL, gen, func(cur *NASTarget) {
			cur.ActiveSnapshot = nil
			cur.Registered = false
			cur.CurrentState = CurrentRegistering
			cur.LastSync = time.Now().Format(time.RFC3339)
		}) {
			return ErrRegistrationCanceled, false
		}
	}

	// Step 2: Check local model health; if model is failed, stop blind retry loop.
	if failed, reason := r.manager.IsModelFailed(); failed {
		err := fmt.Errorf("%w: %s", ErrModelHealthFailed, reason)
		r.updateTargetForGeneration(nasURL, gen, func(cur *NASTarget) {
			cur.LastSync = time.Now().Format(time.RFC3339)
			cur.LastError = err.Error()
			cur.CurrentState = CurrentUnknown
			cur.NextRetryAt = ""
		})
		return err, false
	}

	// Step 3: Send POST with frozen pending_snapshot + manifest icon under workerCtx.
	if !r.updateTargetForGeneration(nasURL, gen, func(cur *NASTarget) {
		cur.CurrentState = CurrentRegistering
		cur.NextRetryAt = ""
	}) {
		return ErrRegistrationCanceled, false
	}

	regCtx, cancelReg := context.WithTimeout(ctx, r.attemptTimeout())
	regErr := r.nas.Register(regCtx, pending.NASURL, pending.ToRegisterRequest(m.IconDataURL))
	cancelReg()

	// Generation check BEFORE applying result:
	// Once POST was dispatched, if generation became obsolete—whether POST returned success,
	// cancel, timeout, connection reset, or other unknown error—NEVER overwrite newer generation's
	// local state AND ALWAYS run compensating DELETE with the frozen pending snapshot!
	if !r.isCurrentGeneration(nasURL, gen) {
		if regErr == nil || !isLocalPreFlightError(regErr) {
			r.compensateStalePost(nasURL, gen, pending)
		}
		return ErrRegistrationCanceled, false
	}

	now := time.Now().Format(time.RFC3339)
	if regErr != nil {
		retryable, _ := ClassifyRetry(regErr)
		unknownRemote := isUnknownRemoteOutcome(regErr)
		r.updateTargetForGeneration(nasURL, gen, func(cur *NASTarget) {
			cur.LastSync = now
			cur.LastError = formatNASError(regErr)
			if unknownRemote {
				// Unknown remote outcome while generation unchanged:
				// NEVER falsely declare unregistered; track as orphan candidate until a retry confirms success or cleanup succeeds!
				appendOrphanCandidate(cur, gen, pending, "remote POST outcome unknown: "+formatNASError(regErr))
				cur.CurrentState = CurrentUnknown
			} else if cur.ActiveSnapshot != nil || len(cur.OrphanSnapshots) > 0 {
				cur.CurrentState = CurrentUnknown
			} else {
				cur.CurrentState = CurrentUnregistered
			}
			if !retryable {
				cur.NextRetryAt = ""
			}
		})
		return regErr, retryable
	}

	applied := r.updateTargetForGeneration(nasURL, gen, func(cur *NASTarget) {
		cur.ActiveSnapshot = pending.Clone()
		cur.PendingSnapshot = nil
		cur.Registered = true
		cur.LegacyRegistered = false
		cur.LegacyConfirmationRequired = false
		cur.CurrentState = CurrentRegistered
		cur.AppliedGeneration = gen
		cur.RetryAttempt = 0
		cur.NextRetryAt = ""
		cur.LastError = ""
		cur.LastSync = now
		// Clear any orphan candidate that matches this newly confirmed active binding.
		removeOrphanBindingFromTarget(cur, pending)
	})
	if !applied {
		r.compensateStalePost(nasURL, gen, pending)
		return ErrRegistrationCanceled, false
	}
	return nil, false
}

// compensateStalePost sends compensating DELETE for a stale generation's frozen snapshot.
// If DELETE succeeds (2xx or 404), removes any WAL orphan entry for this snapshot.
// If DELETE fails, persists/updates the snapshot in OrphanSnapshots and refuses clean unregistered state.
func (r *RegistrationManager) compensateStalePost(nasURL string, staleGen int64, staleSnap *RegistrationSnapshot) {
	if staleSnap == nil {
		return
	}
	cfg := r.store.Get()
	if idx := findTargetIndexByURL(cfg.NASTargets, nasURL); idx >= 0 {
		if curActive := cfg.NASTargets[idx].ActiveSnapshot; curActive != nil && curActive.SameBinding(staleSnap) {
			r.removeOrphanBinding(nasURL, staleSnap)
			return
		}
	}

	compCtx, cancel := r.compensationContext()
	defer cancel()
	compErr := r.nas.Unregister(compCtx, staleSnap.NASURL, staleSnap.ToRegisterRequest(""))
	if compErr == nil || isNotFoundError(compErr) {
		// Compensating DELETE succeeded: clear any write-ahead orphan entry for this binding!
		r.removeOrphanBinding(nasURL, staleSnap)
		return
	}

	now := time.Now().Format(time.RFC3339)
	errText := formatNASError(compErr)
	orphan := OrphanSnapshot{
		Generation: staleGen,
		Snapshot:   staleSnap.Clone(),
		LastError:  errText,
		RecordedAt: now,
	}
	_, _ = r.store.Update(func(c *Config) error {
		i := findTargetIndexByURL(c.NASTargets, nasURL)
		if i < 0 {
			c.NASTargets = append(c.NASTargets, NASTarget{
				URL:             nasURL,
				AutoRestore:     false,
				DesiredState:    DesiredUnregistered,
				CurrentState:    CurrentUnknown,
				Generation:      staleGen + 1,
				OrphanSnapshots: []OrphanSnapshot{orphan},
				LastError:       fmt.Sprintf("过期 generation %d 补偿注销失败，已保留残留快照待处理: %s", staleGen, errText),
				LastSync:        now,
			})
			return nil
		}
		t := &c.NASTargets[i]
		upsertOrphanSnapshot(t, orphan)
		if t.CurrentState == CurrentUnregistered {
			t.CurrentState = CurrentUnknown
		}
		t.LastError = fmt.Sprintf("过期 generation %d 补偿注销失败，已保留残留快照待处理: %s", staleGen, errText)
		t.LastSync = now
		return nil
	})
}

func appendOrphanCandidate(t *NASTarget, gen int64, snap *RegistrationSnapshot, reason string) {
	if snap == nil {
		return
	}
	upsertOrphanSnapshot(t, OrphanSnapshot{
		Generation: gen,
		Snapshot:   snap.Clone(),
		LastError:  reason,
		RecordedAt: time.Now().Format(time.RFC3339),
	})
}

func upsertOrphanSnapshot(t *NASTarget, orphan OrphanSnapshot) {
	for i := range t.OrphanSnapshots {
		if t.OrphanSnapshots[i].Snapshot.SameBinding(orphan.Snapshot) {
			t.OrphanSnapshots[i] = orphan
			return
		}
	}
	t.OrphanSnapshots = append(t.OrphanSnapshots, orphan)
}

func removeOrphanBindingFromTarget(t *NASTarget, snap *RegistrationSnapshot) {
	if snap == nil || len(t.OrphanSnapshots) == 0 {
		return
	}
	var kept []OrphanSnapshot
	for _, o := range t.OrphanSnapshots {
		if o.Snapshot == nil || o.Snapshot.SameBinding(snap) {
			continue
		}
		kept = append(kept, o)
	}
	t.OrphanSnapshots = kept
}

func (r *RegistrationManager) removeOrphanBinding(nasURL string, snap *RegistrationSnapshot) {
	if snap == nil {
		return
	}
	_, _ = r.store.Update(func(c *Config) error {
		i := findTargetIndexByURL(c.NASTargets, nasURL)
		if i < 0 {
			return nil
		}
		removeOrphanBindingFromTarget(&c.NASTargets[i], snap)
		return nil
	})
}

func isNotFoundError(err error) bool {
	var nasErr *NASError
	return errors.As(err, &nasErr) && nasErr.StatusCode == http.StatusNotFound
}

func (r *RegistrationManager) clearActiveAfterDelete(nasURL string, gen int64) {
	now := time.Now().Format(time.RFC3339)
	r.updateTargetForGeneration(nasURL, gen, func(t *NASTarget) {
		t.ActiveSnapshot = nil
		t.PendingSnapshot = nil
		t.Registered = false
		t.LegacyRegistered = false
		t.LastSync = now
	})
}

func (r *RegistrationManager) finalizeUnregisteredIfClean(nasURL string, gen int64) {
	now := time.Now().Format(time.RFC3339)
	r.updateTargetForGeneration(nasURL, gen, func(t *NASTarget) {
		if t.ActiveSnapshot == nil && t.PendingSnapshot == nil && !t.Registered && !t.LegacyRegistered && len(t.OrphanSnapshots) == 0 {
			t.CurrentState = CurrentUnregistered
			if t.DesiredState == DesiredUnregistered {
				t.AppliedGeneration = gen
			}
			t.RetryAttempt = 0
			t.NextRetryAt = ""
			t.LastError = ""
			t.LastSync = now
		}
	})
}

func (r *RegistrationManager) recordUnregisterFailure(nasURL string, gen int64, err error) {
	now := time.Now().Format(time.RFC3339)
	r.updateTargetForGeneration(nasURL, gen, func(t *NASTarget) {
		t.CurrentState = CurrentUnknown
		t.NextRetryAt = ""
		t.LastError = formatNASError(err)
		t.LastSync = now
	})
}

func (r *RegistrationManager) markAutoRestoreTargetsManifestError(err error) {
	now := time.Now().Format(time.RFC3339)
	_, _ = r.store.Update(func(c *Config) error {
		for i := range c.NASTargets {
			t := &c.NASTargets[i]
			if t.AutoRestore && !t.LegacyConfirmationRequired && t.DesiredState == DesiredRegistered {
				t.LastError = err.Error()
				t.LastSync = now
			}
		}
		return nil
	})
}

func (r *RegistrationManager) isCurrentGeneration(nasURL string, gen int64) bool {
	cfg := r.store.Get()
	idx := findTargetIndexByURL(cfg.NASTargets, nasURL)
	return idx >= 0 && cfg.NASTargets[idx].Generation == gen
}

func (r *RegistrationManager) currentRetryAttempt(nasURL string, gen int64) int {
	cfg := r.store.Get()
	idx := findTargetIndexByURL(cfg.NASTargets, nasURL)
	if idx < 0 || cfg.NASTargets[idx].Generation != gen {
		return -1
	}
	return cfg.NASTargets[idx].RetryAttempt
}

func (r *RegistrationManager) updateTargetForGeneration(nasURL string, gen int64, fn func(*NASTarget)) bool {
	applied := false
	_, _ = r.store.Update(func(c *Config) error {
		idx := findTargetIndexByURL(c.NASTargets, nasURL)
		if idx < 0 || c.NASTargets[idx].Generation != gen {
			return nil
		}
		fn(&c.NASTargets[idx])
		applied = true
		return nil
	})
	return applied
}

func (r *RegistrationManager) attemptTimeout() time.Duration {
	if r.AttemptTimeout > 0 {
		return r.AttemptTimeout
	}
	return defaultPerAttemptTimout
}

func (r *RegistrationManager) computeBackoff(attempt int) time.Duration {
	base := r.BaseBackoff
	if base <= 0 {
		base = defaultBaseBackoff
	}
	maxD := r.MaxBackoff
	if maxD <= 0 {
		maxD = defaultMaxBackoff
	}
	d := base
	for i := 0; i < attempt; i++ {
		d *= 2
		if d >= maxD {
			d = maxD
			break
		}
	}
	jitter := 0.75 + rand.Float64()*0.5
	out := time.Duration(float64(d) * jitter)
	if out > maxD {
		out = maxD
	}
	if out < 5*time.Millisecond {
		out = 5 * time.Millisecond
	}
	return out
}

func findTargetIndexByURL(list []NASTarget, nasURL string) int {
	want := targetKey(nasURL)
	for i, cur := range list {
		if targetKey(cur.URL) == want {
			return i
		}
	}
	return -1
}
