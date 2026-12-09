package panel

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

const (
	ExpandPluginType = "ImageTextToVector"
	DefaultPluginID  = "lumichera_plugin_imgtext_to_vector"

	lumicheraServicePublicKeyPath  = "/config/rsa/publickey"
	lumicheraServiceRegisterPath   = "/appstore/expand/register"
	lumicheraServiceUnregisterPath = "/appstore/expand/register/delete"
	lumicheraServiceHTTPTimeout    = 15 * time.Second
	maxLumicheraServiceErrBody     = 2048
)

var appIDPattern = regexp.MustCompile(`^[A-Za-z0-9_.-]+$`)

var (
	ErrInvalidLumicheraServiceURL   = errors.New("invalid lumichera_service URL (must start with http:// or https://)")
	ErrInvalidAppID                 = errors.New("invalid app id")
	ErrInvalidAppName               = errors.New("app name must be 1..32 UTF-8 bytes")
	ErrServiceURLReq                = errors.New("service advertise URL is required")
	ErrServiceKeyReq                = errors.New("service bearer token is required")
	ErrVersionRequired              = errors.New("plugin version from manifest is required")
	ErrTypeRequired                 = errors.New("plugin type from manifest is required")
	ErrProtoRequired                = errors.New("plugin protocol_version from manifest is required")
	ErrLumicheraServiceBadRequest   = errors.New("lumichera_service rejected registration request")
	ErrLumicheraServiceUnauthorized = errors.New("lumichera_service rejected credentials or timestamp")
	ErrLumicheraServiceForbidden    = errors.New("lumichera_service denied permission")
	ErrLumicheraServiceConflict     = errors.New("lumichera_service reported registration conflict")
	ErrLumicheraServiceModeConflict = errors.New("lumichera_service reported plugin identity or mode conflict")
	ErrLumicheraServiceUnreachable  = errors.New("lumichera_service reported service unreachable on /model/status")
	ErrLumicheraServiceProbeFailed  = errors.New("lumichera_service health probe failed")
)

// LumicheraServiceError classifies lumichera_service registration/unregistration failures for bounded retry decisions.
type LumicheraServiceError struct {
	Method     string
	StatusCode int
	Code       string
	Message    string
	Network    bool
	Err        error
}

func (e *LumicheraServiceError) Error() string {
	if e == nil {
		return ""
	}
	if e.Err != nil {
		if e.Message != "" {
			return fmt.Sprintf("%s: %s", e.Err.Error(), e.Message)
		}
		return e.Err.Error()
	}
	if e.StatusCode > 0 {
		return fmt.Sprintf("lumichera_service %s returned HTTP %d: %s", e.Method, e.StatusCode, e.Message)
	}
	return e.Message
}

func (e *LumicheraServiceError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Err
}

// ClassifyRetry decides whether an error is eligible for bounded automatic retry.
// Never retries 400/401/403, identity/mode conflicts, revocation, manifest/model-sha errors,
// or 500 health failures in a blind loop.
func ClassifyRetry(err error) (retryable bool, manualAttention bool) {
	if err == nil {
		return false, false
	}
	if errors.Is(err, context.Canceled) {
		return false, false
	}
	if errors.Is(err, ErrManifestInvalid) {
		return false, true
	}
	if errors.Is(err, ErrLumicheraServiceBadRequest) ||
		errors.Is(err, ErrLumicheraServiceUnauthorized) ||
		errors.Is(err, ErrLumicheraServiceForbidden) ||
		errors.Is(err, ErrLumicheraServiceModeConflict) {
		return false, true
	}

	var svcErr *LumicheraServiceError
	if errors.As(err, &svcErr) {
		if svcErr.Network {
			return true, false
		}
		switch svcErr.StatusCode {
		case http.StatusRequestTimeout,
			http.StatusTooManyRequests,
			http.StatusBadGateway,
			http.StatusServiceUnavailable,
			http.StatusGatewayTimeout:
			return true, false
		case http.StatusConflict:
			if isNonRetryableConflict(svcErr.Code, svcErr.Message) {
				return false, true
			}
			return true, false
		case http.StatusInternalServerError:
			return false, true
		case http.StatusBadRequest, http.StatusUnauthorized, http.StatusForbidden:
			return false, true
		default:
			return false, true
		}
	}

	if errors.Is(err, context.DeadlineExceeded) {
		return true, false
	}
	var netErr net.Error
	if errors.As(err, &netErr) {
		return true, false
	}
	return false, true
}

func isNonRetryableConflict(code, msg string) bool {
	combined := strings.ToLower(code + " " + msg)
	for _, marker := range []string{
		"mode",
		"managed",
		"identity",
		"id_conflict",
		"type_conflict",
		"protocol",
		"revok",
		"sha256",
		"digest",
		"manifest",
		"forbidden",
		"unauthorized",
	} {
		if strings.Contains(combined, marker) {
			return true
		}
	}
	return false
}

// ExternalRegisterRequest strictly matches lumichera_service external registration payload.
// Identity fields MUST originate exclusively from manifest.json.
type ExternalRegisterRequest struct {
	ID              string `json:"id"`
	Name            string `json:"name"`
	Type            string `json:"type"`
	URL             string `json:"url"`
	Key             string `json:"key"`
	Version         string `json:"version"`
	ProtocolVersion string `json:"protocol_version,omitempty"`
	Timestamp       string `json:"time"`
	Icon            string `json:"icon"`
	Author          string `json:"author"`
	Description     string `json:"description"`
	Homepage        string `json:"homepage"`
}

// LumicheraServiceClient handles hybrid-encrypted POST /appstore/expand/register
// and POST /appstore/expand/register/delete calls.
type LumicheraServiceClient struct {
	HTTP *http.Client
}

func NewLumicheraServiceClient() *LumicheraServiceClient {
	return &LumicheraServiceClient{
		HTTP: &http.Client{Timeout: lumicheraServiceHTTPTimeout},
	}
}

func (c *LumicheraServiceClient) httpClient() *http.Client {
	if c != nil && c.HTTP != nil {
		return c.HTTP
	}
	return &http.Client{Timeout: lumicheraServiceHTTPTimeout}
}

// ValidateAppID checks four-party primary key constraints.
func ValidateAppID(id string) error {
	id = strings.TrimSpace(id)
	if id == "" || len(id) > 128 || id == "." || id == ".." || strings.Contains(id, "..") || !appIDPattern.MatchString(id) {
		return fmt.Errorf("%w: %q", ErrInvalidAppID, id)
	}
	return nil
}

// NormalizeHTTPURL normalizes an http:// or https:// base URL (strips trailing slash, rejects userinfo).
func NormalizeHTTPURL(raw string) (string, error) {
	s := strings.TrimRight(strings.TrimSpace(raw), "/")
	if s == "" {
		return "", ErrInvalidLumicheraServiceURL
	}
	u, err := url.Parse(s)
	if err != nil || u.Host == "" || u.User != nil {
		return "", ErrInvalidLumicheraServiceURL
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return "", ErrInvalidLumicheraServiceURL
	}
	return scheme + "://" + u.Host + strings.TrimRight(u.Path, "/"), nil
}

// IconPNGDataURL encodes PNG bytes as a data URL.
func IconPNGDataURL(pngBytes []byte) string {
	if len(pngBytes) == 0 {
		return ""
	}
	return "data:image/png;base64," + base64.StdEncoding.EncodeToString(pngBytes)
}

// FetchPublicKey retrieves the lumichera_service RSA public key from GET /config/rsa/publickey.
func (c *LumicheraServiceClient) FetchPublicKey(ctx context.Context, targetURL string) ([]byte, error) {
	base, err := NormalizeHTTPURL(targetURL)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+lumicheraServicePublicKeyPath, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json")

	resp, err := c.httpClient().Do(req)
	if err != nil {
		return nil, &LumicheraServiceError{
			Method:  http.MethodGet,
			Network: true,
			Message: "fetch lumichera_service public key failed",
			Err:     err,
		}
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, &LumicheraServiceError{
			Method:  http.MethodGet,
			Network: true,
			Message: "read lumichera_service public key response failed",
			Err:     err,
		}
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		code, msg := extractLumicheraServiceCodeAndMessage(body)
		return nil, mapLumicheraServiceStatusError(http.MethodGet, resp.StatusCode, code, msg)
	}

	var envelope struct {
		Data struct {
			PublicKey json.RawMessage `json:"publickey"`
		} `json:"Data"`
	}
	if err := json.Unmarshal(body, &envelope); err != nil {
		return nil, fmt.Errorf("decode lumichera_service public key JSON failed: %w", err)
	}
	rawKey := bytes.TrimSpace(envelope.Data.PublicKey)
	if len(rawKey) == 0 {
		return nil, errors.New("lumichera_service response missing Data.publickey")
	}

	pemBytes, err := decodePublicKeyField(rawKey)
	if err != nil {
		return nil, err
	}
	if _, err := parseRSAPublicKey(pemBytes); err != nil {
		return nil, fmt.Errorf("invalid lumichera_service RSA public key: %w", err)
	}
	return pemBytes, nil
}

func decodePublicKeyField(raw json.RawMessage) ([]byte, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return nil, errors.New("empty PublicKey field")
	}
	if trimmed[0] == '[' {
		var nums []int
		if err := json.Unmarshal(trimmed, &nums); err != nil {
			return nil, fmt.Errorf("decode PublicKey byte array: %w", err)
		}
		out := make([]byte, len(nums))
		for i, n := range nums {
			if n < 0 || n > 255 {
				return nil, errors.New("PublicKey byte array value out of range")
			}
			out[i] = byte(n)
		}
		return out, nil
	}
	var text string
	if err := json.Unmarshal(trimmed, &text); err != nil {
		return nil, fmt.Errorf("decode PublicKey string: %w", err)
	}
	text = strings.TrimSpace(text)
	if strings.HasPrefix(text, "-----BEGIN") {
		return []byte(text), nil
	}
	decoded, err := base64.StdEncoding.DecodeString(text)
	if err != nil {
		return nil, fmt.Errorf("decode base64 PublicKey: %w", err)
	}
	return decoded, nil
}

// Register sends POST /appstore/expand/register.
func (c *LumicheraServiceClient) Register(ctx context.Context, targetURL string, req ExternalRegisterRequest) error {
	return c.send(ctx, http.MethodPost, lumicheraServiceRegisterPath, targetURL, req, true)
}

// Unregister sends POST /appstore/expand/register/delete.
func (c *LumicheraServiceClient) Unregister(ctx context.Context, targetURL string, req ExternalRegisterRequest) error {
	return c.send(ctx, http.MethodPost, lumicheraServiceUnregisterPath, targetURL, req, false)
}

func (c *LumicheraServiceClient) send(ctx context.Context, method, path, targetURL string, req ExternalRegisterRequest, requireIcon bool) error {
	base, err := NormalizeHTTPURL(targetURL)
	if err != nil {
		return err
	}
	if err := ValidateAppID(req.ID); err != nil {
		return err
	}
	req.ID = strings.TrimSpace(req.ID)
	req.Name = strings.TrimSpace(req.Name)
	if req.Name == "" || !utf8.ValidString(req.Name) || len(req.Name) > maxNameUTF8Bytes {
		return ErrInvalidAppName
	}
	req.Type = strings.TrimSpace(req.Type)
	if req.Type == "" {
		return ErrTypeRequired
	}
	svcURL, err := NormalizeHTTPURL(req.URL)
	if err != nil {
		return ErrServiceURLReq
	}
	req.URL = svcURL
	req.Key = strings.TrimSpace(req.Key)
	if req.Key == "" {
		return ErrServiceKeyReq
	}
	req.Version = strings.TrimSpace(req.Version)
	if req.Version == "" {
		return ErrVersionRequired
	}
	if err := ValidateSemVer(req.Version); err != nil {
		return fmt.Errorf("%w: %v", ErrVersionRequired, err)
	}
	req.ProtocolVersion = strings.TrimSpace(req.ProtocolVersion)
	if req.ProtocolVersion == "" {
		return ErrProtoRequired
	}
	if strings.TrimSpace(req.Timestamp) == "" {
		req.Timestamp = strconv.FormatInt(time.Now().Unix(), 10)
	}
	if requireIcon && strings.TrimSpace(req.Icon) == "" {
		return errors.New("icon data URL is required for external registration")
	}

	pubPEM, err := c.FetchPublicKey(ctx, base)
	if err != nil {
		return err
	}
	plain, err := json.Marshal(req)
	if err != nil {
		return err
	}
	info, err := EncryptHybrid(plain, pubPEM)
	if err != nil {
		return err
	}

	form := url.Values{"info": {info}}
	httpReq, err := http.NewRequestWithContext(ctx, method, base+path, strings.NewReader(form.Encode()))
	if err != nil {
		return err
	}
	httpReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")

	resp, err := c.httpClient().Do(httpReq)
	if err != nil {
		return &LumicheraServiceError{
			Method:  method,
			Network: true,
			Message: fmt.Sprintf("request lumichera_service %s failed", method),
			Err:     err,
		}
	}
	defer resp.Body.Close()

	body, _ := io.ReadAll(io.LimitReader(resp.Body, maxLumicheraServiceErrBody))
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		return nil
	}
	code, msg := extractLumicheraServiceCodeAndMessage(body)
	return mapLumicheraServiceStatusError(method, resp.StatusCode, code, msg)
}

func mapLumicheraServiceStatusError(method string, statusCode int, code, msg string) error {
	if msg == "" {
		msg = fmt.Sprintf("HTTP %d", statusCode)
	}
	var sentinel error
	switch statusCode {
	case http.StatusBadRequest:
		sentinel = ErrLumicheraServiceBadRequest
	case http.StatusUnauthorized:
		sentinel = ErrLumicheraServiceUnauthorized
	case http.StatusForbidden:
		sentinel = ErrLumicheraServiceForbidden
	case http.StatusConflict:
		if isNonRetryableConflict(code, msg) {
			sentinel = ErrLumicheraServiceModeConflict
		} else {
			sentinel = ErrLumicheraServiceConflict
		}
	case http.StatusServiceUnavailable:
		sentinel = ErrLumicheraServiceUnreachable
	case http.StatusInternalServerError:
		sentinel = ErrLumicheraServiceProbeFailed
	}
	return &LumicheraServiceError{
		Method:     method,
		StatusCode: statusCode,
		Code:       code,
		Message:    msg,
		Err:        sentinel,
	}
}

func extractLumicheraServiceCodeAndMessage(body []byte) (string, string) {
	body = bytes.TrimSpace(body)
	if len(body) == 0 {
		return "", ""
	}
	var wrap struct {
		Message   string `json:"Message"`
		Msg       string `json:"message"`
		Detail    string `json:"detail"`
		Code      string `json:"Code"`
		ErrorCode string `json:"error_code"`
	}
	if err := json.Unmarshal(body, &wrap); err == nil {
		code := strings.TrimSpace(wrap.Code)
		if code == "" {
			code = strings.TrimSpace(wrap.ErrorCode)
		}
		for _, s := range []string{wrap.Message, wrap.Msg, wrap.Detail} {
			if s = strings.TrimSpace(s); s != "" {
				if code != "" {
					return code, code + ": " + s
				}
				return "", s
			}
		}
		if code != "" {
			return code, code
		}
	}
	s := strings.TrimSpace(string(body))
	if len(s) > 240 {
		s = s[:240] + "..."
	}
	return "", s
}

func extractLumicheraServiceMessage(body []byte) string {
	_, msg := extractLumicheraServiceCodeAndMessage(body)
	return msg
}
