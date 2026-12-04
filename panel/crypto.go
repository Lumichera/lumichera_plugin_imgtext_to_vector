package panel

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"fmt"
	"strings"
)

const (
	hybridAESKeySize = 16
	sessionTokenSize = 32
)

// GenerateToken 生成 32 字节（64 位十六进制）随机 Bearer Token。
func GenerateToken() (string, error) {
	b := make([]byte, sessionTokenSize)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

// EncryptHybrid 对齐 lumichera_service 新版混合加密协议（src/utils/encrypt/hybrid.go）：
// - 随机生成 16 字节 AES-128 密钥
// - 使用 AES-128-CBC + PKCS7（IV = aesKey）加密明文并标准 Base64
// - 使用 lumichera_service 公钥以 RSA-OAEP(SHA-256) 加密 aesKey 并标准 Base64
// - 拼接为 "<keyB64>.<dataB64>"
func EncryptHybrid(plain, pubPEM []byte) (string, error) {
	if len(plain) == 0 {
		return "", errors.New("plain payload is empty")
	}
	pub, err := parseRSAPublicKey(pubPEM)
	if err != nil {
		return "", err
	}

	aesKey := make([]byte, hybridAESKeySize)
	if _, err := rand.Read(aesKey); err != nil {
		return "", err
	}

	block, err := aes.NewCipher(aesKey)
	if err != nil {
		return "", err
	}
	padded := pkcs7Pad(plain, block.BlockSize())
	encrypted := make([]byte, len(padded))
	cipher.NewCBCEncrypter(block, aesKey[:block.BlockSize()]).CryptBlocks(encrypted, padded)

	wrappedKey, err := rsa.EncryptOAEP(sha256.New(), rand.Reader, pub, aesKey, nil)
	if err != nil {
		return "", fmt.Errorf("rsa encrypt failed: %w", err)
	}

	return base64.StdEncoding.EncodeToString(wrappedKey) + "." + base64.StdEncoding.EncodeToString(encrypted), nil
}

// DecryptHybrid 解密 EncryptHybrid 生成的信封（用于单元测试校验与 lumichera_service 完全互操作）。
func DecryptHybrid(info string, privPEM []byte) ([]byte, error) {
	keyB64, dataB64, ok := strings.Cut(strings.TrimSpace(info), ".")
	if !ok || keyB64 == "" || dataB64 == "" {
		return nil, errors.New("invalid hybrid info envelope")
	}
	wrapped, err := base64.StdEncoding.DecodeString(keyB64)
	if err != nil {
		return nil, fmt.Errorf("decode key: %w", err)
	}
	data, err := base64.StdEncoding.DecodeString(dataB64)
	if err != nil {
		return nil, fmt.Errorf("decode data: %w", err)
	}

	block, _ := pem.Decode(privPEM)
	if block == nil {
		return nil, errors.New("invalid private key pem")
	}
	priv, err := x509.ParsePKCS1PrivateKey(block.Bytes)
	if err != nil {
		k, err8 := x509.ParsePKCS8PrivateKey(block.Bytes)
		if err8 != nil {
			return nil, fmt.Errorf("parse private key: %w", err)
		}
		rsaPriv, ok := k.(*rsa.PrivateKey)
		if !ok {
			return nil, errors.New("private key is not rsa")
		}
		priv = rsaPriv
	}

	aesKey, err := rsa.DecryptOAEP(sha256.New(), rand.Reader, priv, wrapped, nil)
	if err != nil {
		return nil, fmt.Errorf("rsa decrypt failed: %w", err)
	}
	cb, err := aes.NewCipher(aesKey)
	if err != nil {
		return nil, err
	}
	if len(data) == 0 || len(data)%cb.BlockSize() != 0 {
		return nil, errors.New("invalid ciphertext length")
	}
	plain := make([]byte, len(data))
	cipher.NewCBCDecrypter(cb, aesKey[:cb.BlockSize()]).CryptBlocks(plain, data)
	return pkcs7Unpad(plain, cb.BlockSize())
}

func parseRSAPublicKey(raw []byte) (*rsa.PublicKey, error) {
	block, _ := pem.Decode(bytes.TrimSpace(raw))
	if block == nil {
		return nil, errors.New("invalid public key pem")
	}
	if pkix, err := x509.ParsePKIXPublicKey(block.Bytes); err == nil {
		pub, ok := pkix.(*rsa.PublicKey)
		if !ok {
			return nil, errors.New("public key is not rsa")
		}
		return pub, nil
	}
	if pkcs1, err := x509.ParsePKCS1PublicKey(block.Bytes); err == nil {
		return pkcs1, nil
	}
	return nil, errors.New("unsupported rsa public key format")
}

func pkcs7Pad(data []byte, blockSize int) []byte {
	padLen := blockSize - len(data)%blockSize
	return append(append([]byte(nil), data...), bytes.Repeat([]byte{byte(padLen)}, padLen)...)
}

func pkcs7Unpad(data []byte, blockSize int) ([]byte, error) {
	if len(data) == 0 {
		return nil, errors.New("empty padded data")
	}
	padLen := int(data[len(data)-1])
	if padLen <= 0 || padLen > blockSize || padLen > len(data) {
		return nil, errors.New("invalid pkcs7 padding")
	}
	for _, b := range data[len(data)-padLen:] {
		if int(b) != padLen {
			return nil, errors.New("invalid pkcs7 padding bytes")
		}
	}
	return data[:len(data)-padLen], nil
}
