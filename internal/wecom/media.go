package wecom

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path/filepath"
	"strings"
	"time"
)

const MaxMediaBytes = 20 << 20 // 20 MiB

// DecodeAESKey decodes a WeCom WS media AES key (standard/URL-safe Base64 with
// optional padding, or 64-char hex) into a 32-byte AES-256 key.
func DecodeAESKey(aesKey string) ([]byte, error) {
	s := strings.TrimSpace(aesKey)
	if s == "" {
		return nil, fmt.Errorf("wecom: empty aeskey")
	}
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case ' ', '\t', '\r', '\n':
			continue
		default:
			b.WriteByte(s[i])
		}
	}
	s = b.String()

	if len(s) == 64 && isHex(s) {
		key, err := hex.DecodeString(s)
		if err != nil {
			return nil, fmt.Errorf("wecom: decode hex aeskey: %w", err)
		}
		if len(key) != 32 {
			return nil, fmt.Errorf("wecom: hex aeskey length %d, want 32", len(key))
		}
		return key, nil
	}

	s = strings.ReplaceAll(s, "-", "+")
	s = strings.ReplaceAll(s, "_", "/")
	switch len(s) % 4 {
	case 0:
	case 2:
		s += "=="
	case 3:
		s += "="
	default:
		return nil, fmt.Errorf("wecom: invalid base64 aeskey length")
	}
	key, err := base64.StdEncoding.DecodeString(s)
	if err != nil {
		return nil, fmt.Errorf("wecom: decode base64 aeskey: %w", err)
	}
	if len(key) < 32 {
		return nil, fmt.Errorf("wecom: aeskey decoded length %d, need >= 32", len(key))
	}
	return key[:32], nil
}

func isHex(s string) bool {
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')) {
			return false
		}
	}
	return true
}

// DecryptMedia decrypts WeCom WS media bytes using AES-256-CBC (IV = key[:16])
// and PKCS#7 unpadding (32-byte block size used by WeCom).
func DecryptMedia(ciphertext []byte, aesKey string) ([]byte, error) {
	if len(ciphertext) == 0 {
		return nil, fmt.Errorf("wecom: empty ciphertext")
	}
	if len(ciphertext)%aes.BlockSize != 0 {
		return nil, fmt.Errorf("wecom: ciphertext length %d not aligned to AES block size", len(ciphertext))
	}
	key, err := DecodeAESKey(aesKey)
	if err != nil {
		return nil, err
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	plain := make([]byte, len(ciphertext))
	cipher.NewCBCDecrypter(block, key[:aes.BlockSize]).CryptBlocks(plain, ciphertext)
	return unpadPKCS7WeCom(plain)
}

func unpadPKCS7WeCom(data []byte) ([]byte, error) {
	if len(data) == 0 {
		return nil, fmt.Errorf("wecom: empty padded plaintext")
	}
	pad := int(data[len(data)-1])
	if pad < 1 || pad > 32 || pad > len(data) {
		return nil, fmt.Errorf("wecom: invalid pkcs7 pad %d", pad)
	}
	for i := len(data) - pad; i < len(data); i++ {
		if int(data[i]) != pad {
			return nil, fmt.Errorf("wecom: corrupted pkcs7 padding")
		}
	}
	return data[:len(data)-pad], nil
}

func ParseContentDispositionFilename(h string) string {
	h = strings.TrimSpace(h)
	if h == "" {
		return ""
	}
	lower := strings.ToLower(h)
	if idx := strings.Index(lower, "filename*="); idx >= 0 {
		val := strings.TrimSpace(h[idx+len("filename*="):])
		if semi := strings.IndexByte(val, ';'); semi >= 0 {
			val = strings.TrimSpace(val[:semi])
		}
		if after, ok := strings.CutPrefix(val, "UTF-8''"); ok {
			if dec, err := url.QueryUnescape(after); err == nil {
				return sanitizeFilename(dec)
			}
			return sanitizeFilename(after)
		}
		if after, ok := strings.CutPrefix(val, "utf-8''"); ok {
			if dec, err := url.QueryUnescape(after); err == nil {
				return sanitizeFilename(dec)
			}
			return sanitizeFilename(after)
		}
	}
	if idx := strings.Index(lower, "filename="); idx >= 0 {
		val := strings.TrimSpace(h[idx+len("filename="):])
		if semi := strings.IndexByte(val, ';'); semi >= 0 {
			val = strings.TrimSpace(val[:semi])
		}
		val = strings.Trim(val, `"`)
		if dec, err := url.QueryUnescape(val); err == nil {
			return sanitizeFilename(dec)
		}
		return sanitizeFilename(val)
	}
	return ""
}

func sanitizeFilename(name string) string {
	name = strings.ReplaceAll(name, `\`, "/")
	base := filepath.Base(strings.TrimSpace(name))
	if base == "" || base == "." || base == "/" || base == ".." {
		return ""
	}
	var out strings.Builder
	for _, r := range base {
		switch r {
		case '<', '>', ':', '"', '/', '\\', '|', '?', '*':
			out.WriteByte('_')
		default:
			if r >= 0x20 {
				out.WriteRune(r)
			}
		}
	}
	return strings.TrimSpace(out.String())
}

func DownloadMedia(ctx context.Context, mediaURL, aesKey, fallbackName string) ([]byte, string, string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, mediaURL, nil)
	if err != nil {
		return nil, "", "", err
	}
	client := &http.Client{Timeout: 60 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return nil, "", "", err
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, "", "", fmt.Errorf("wecom: media download HTTP %s", resp.Status)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, MaxMediaBytes+1))
	if err != nil {
		return nil, "", "", err
	}
	if len(raw) > MaxMediaBytes {
		return nil, "", "", fmt.Errorf("wecom: media exceeds %d bytes", MaxMediaBytes)
	}
	if strings.TrimSpace(aesKey) != "" {
		raw, err = DecryptMedia(raw, aesKey)
		if err != nil {
			return nil, "", "", err
		}
	}
	fileName := ParseContentDispositionFilename(resp.Header.Get("Content-Disposition"))
	if fileName == "" {
		fileName = sanitizeFilename(fallbackName)
	}
	mimeType := detectMime(fileName, raw)
	return raw, fileName, mimeType, nil
}

func detectMime(fileName string, data []byte) string {
	ext := strings.ToLower(filepath.Ext(fileName))
	switch ext {
	case ".png":
		return "image/png"
	case ".jpg", ".jpeg":
		return "image/jpeg"
	case ".gif":
		return "image/gif"
	case ".webp":
		return "image/webp"
	case ".pdf":
		return "application/pdf"
	case ".json":
		return "application/json"
	case ".md", ".markdown":
		return "text/markdown"
	case ".txt", ".log", ".yaml", ".yml", ".xml", ".csv", ".sql":
		return "text/plain"
	}
	if len(data) > 0 {
		return http.DetectContentType(data)
	}
	return "application/octet-stream"
}

func ImageExtForMime(mimeType string) string {
	switch strings.ToLower(mimeType) {
	case "image/png":
		return ".png"
	case "image/gif":
		return ".gif"
	case "image/webp":
		return ".webp"
	default:
		return ".jpg"
	}
}
