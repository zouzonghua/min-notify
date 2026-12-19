package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func setupTestEnv(t *testing.T, token string) {
	t.Helper()
	dir := t.TempDir()
	configFile = filepath.Join(dir, "config.json")
	apiToken = token
	configLock.Lock()
	config = Config{}
	configLock.Unlock()
}

func TestLoadDefaultAndEmptyConfig(t *testing.T) {
	setupTestEnv(t, "")
	if err := loadConfig(); err != nil {
		t.Fatalf("loadConfig failed: %v", err)
	}
	if config.SMTPServer != "smtp.qq.com" || config.SMTPPort != 465 {
		t.Fatalf("unexpected default config: %+v", config)
	}
	info, err := os.Stat(configFile)
	if err != nil {
		t.Fatalf("stat configFile failed: %v", err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("expected 0600 permissions, got %o", info.Mode().Perm())
	}

	// Empty JSON object should still populate defaults
	if err := os.WriteFile(configFile, []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := loadConfig(); err != nil {
		t.Fatalf("loadConfig on empty json failed: %v", err)
	}
	if config.SMTPServer != "smtp.qq.com" || config.SMTPPort != 465 {
		t.Fatalf("expected defaults for empty json, got: %+v", config)
	}
}

func TestConfigMaskingAndPreservePassword(t *testing.T) {
	setupTestEnv(t, "")
	if err := loadConfig(); err != nil {
		t.Fatal(err)
	}
	mux := newMux()

	// Save initial config with password
	body := `{"smtp_server":"smtp.example.com","smtp_port":587,"smtp_user":"bot@example.com","smtp_pass":"secret-pass","sender_name":"Bot","to_email":"me@example.com"}`
	req := httptest.NewRequest(http.MethodPost, "/api/config", strings.NewReader(body))
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}

	// GET must not expose smtp_pass
	req = httptest.NewRequest(http.MethodGet, "/api/config", nil)
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", rec.Code)
	}
	var pub PublicConfig
	if err := json.Unmarshal(rec.Body.Bytes(), &pub); err != nil {
		t.Fatal(err)
	}
	if pub.SMTPPass != "" || !pub.HasPassword {
		t.Fatalf("expected masked password with has_password=true, got %+v", pub)
	}

	// POST with empty smtp_pass should preserve existing password
	body2 := `{"smtp_server":"smtp.example.com","smtp_port":465,"smtp_user":"bot@example.com","smtp_pass":"","sender_name":"Bot2","to_email":"me@example.com"}`
	req = httptest.NewRequest(http.MethodPost, "/api/config", strings.NewReader(body2))
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", rec.Code)
	}
	if config.SMTPPass != "secret-pass" || config.SMTPPort != 465 {
		t.Fatalf("expected password preserved and port updated, got %+v", config)
	}
}

func TestAuthTokenEnforcement(t *testing.T) {
	setupTestEnv(t, "top-secret-token")
	if err := loadConfig(); err != nil {
		t.Fatal(err)
	}
	mux := newMux()

	// Unauthorized without header
	req := httptest.NewRequest(http.MethodGet, "/api/config", nil)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401, got %d", rec.Code)
	}

	// Authorized with Bearer token
	req = httptest.NewRequest(http.MethodGet, "/api/config", nil)
	req.Header.Set("Authorization", "Bearer top-secret-token")
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 with bearer token, got %d", rec.Code)
	}

	// Healthz remains accessible without token
	req = httptest.NewRequest(http.MethodGet, "/healthz", nil)
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 for /healthz, got %d", rec.Code)
	}
}

func TestBuildEmailMessageSanitizesHeadersAndEncodesUTF8(t *testing.T) {
	cfg := Config{
		SMTPUser:   "sender@example.com\r\nBcc: evil@example.com",
		SenderName: "系统通知\r\nX-Injected: yes",
		ToEmail:    "target@example.com",
	}
	msg := buildEmailMessage(cfg, "告警标题\r\nBcc: evil2@example.com", "正文内容")

	parts := bytes.SplitN([]byte(msg), []byte("\r\n\r\n"), 2)
	if len(parts) != 2 {
		t.Fatalf("expected header/body separator")
	}
	headers := string(parts[0])
	if strings.Contains(headers, "\r\nBcc:") || strings.Contains(headers, "\r\nX-Injected:") {
		t.Fatalf("header injection not stripped: %s", headers)
	}
	if !strings.Contains(headers, "=?utf-8?") {
		t.Fatalf("expected RFC 2047 UTF-8 encoding in headers: %s", headers)
	}
}
