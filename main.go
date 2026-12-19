package main

import (
	"crypto/subtle"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"mime"
	"net"
	"net/http"
	"net/smtp"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

type Config struct {
	SMTPServer string `json:"smtp_server"`
	SMTPPort   int    `json:"smtp_port"`
	SMTPUser   string `json:"smtp_user"`
	SMTPPass   string `json:"smtp_pass"`
	SenderName string `json:"sender_name"`
	ToEmail    string `json:"to_email"`
}

type PublicConfig struct {
	SMTPServer  string `json:"smtp_server"`
	SMTPPort    int    `json:"smtp_port"`
	SMTPUser    string `json:"smtp_user"`
	SMTPPass    string `json:"smtp_pass"`
	HasPassword bool   `json:"has_password"`
	SenderName  string `json:"sender_name"`
	ToEmail     string `json:"to_email"`
}

type Notification struct {
	Title   string `json:"title"`
	Message string `json:"message"`
}

const (
	maxBodyBytes    = 1 << 20 // 1 MiB
	smtpDialTimeout = 15 * time.Second
	smtpOpTimeout   = 30 * time.Second
)

var (
	config     Config
	configLock sync.RWMutex
	configFile = "./data/config.json"
	apiToken   string
)

// ---------------- 配置管理 ----------------

func defaultConfig() Config {
	return Config{
		SMTPServer: "smtp.qq.com",
		SMTPPort:   465,
		SenderName: "系统通知",
	}
}

func loadConfig() error {
	if _, err := os.Stat(configFile); os.IsNotExist(err) {
		log.Printf("[配置] 配置文件不存在，创建默认配置: %s", configFile)
		cfg := defaultConfig()
		configLock.Lock()
		config = cfg
		configLock.Unlock()
		return saveConfig(cfg)
	}

	data, err := os.ReadFile(configFile)
	if err != nil {
		return fmt.Errorf("读取配置失败: %w", err)
	}

	cfg := defaultConfig()
	if len(strings.TrimSpace(string(data))) > 0 {
		if err := json.Unmarshal(data, &cfg); err != nil {
			return fmt.Errorf("解析配置失败: %w", err)
		}
	}
	if cfg.SMTPServer == "" {
		cfg.SMTPServer = "smtp.qq.com"
	}
	if cfg.SMTPPort == 0 {
		cfg.SMTPPort = 465
	}
	if cfg.SenderName == "" {
		cfg.SenderName = "系统通知"
	}

	configLock.Lock()
	config = cfg
	configLock.Unlock()

	log.Printf("[配置] 加载成功 - SMTP服务器: %s:%d, 用户: %s, 发件人名称: %s",
		cfg.SMTPServer, cfg.SMTPPort, cfg.SMTPUser, cfg.SenderName)
	return nil
}

func saveConfig(cfg Config) error {
	dir := filepath.Dir(configFile)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("创建配置目录失败: %w", err)
	}
	data, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return fmt.Errorf("序列化配置失败: %w", err)
	}

	tmpFile := configFile + ".tmp"
	if err := os.WriteFile(tmpFile, data, 0o600); err != nil {
		return fmt.Errorf("写入临时配置失败: %w", err)
	}
	if err := os.Rename(tmpFile, configFile); err != nil {
		_ = os.Remove(tmpFile)
		return fmt.Errorf("替换配置文件失败: %w", err)
	}
	log.Printf("[配置] 保存成功 - SMTP服务器: %s:%d, 用户: %s, 收件人: %s",
		cfg.SMTPServer, cfg.SMTPPort, cfg.SMTPUser, cfg.ToEmail)
	return nil
}

// ---------------- 邮件构造与发送 ----------------

func sanitizeHeaderValue(v string) string {
	v = strings.ReplaceAll(v, "\r", "")
	v = strings.ReplaceAll(v, "\n", "")
	return strings.TrimSpace(v)
}

func buildEmailMessage(cfg Config, subject, body string) string {
	safeUser := sanitizeHeaderValue(cfg.SMTPUser)
	safeTo := sanitizeHeaderValue(cfg.ToEmail)
	safeSubject := sanitizeHeaderValue(subject)
	safeSender := sanitizeHeaderValue(cfg.SenderName)

	fromHeader := safeUser
	if safeSender != "" {
		fromHeader = fmt.Sprintf("%s <%s>", mime.QEncoding.Encode("utf-8", safeSender), safeUser)
	}

	var b strings.Builder
	b.WriteString("From: " + fromHeader + "\r\n")
	b.WriteString("To: " + safeTo + "\r\n")
	b.WriteString("Subject: " + mime.QEncoding.Encode("utf-8", safeSubject) + "\r\n")
	b.WriteString("Date: " + time.Now().Format(time.RFC1123Z) + "\r\n")
	b.WriteString("MIME-Version: 1.0\r\n")
	b.WriteString("Content-Type: text/plain; charset=UTF-8\r\n")
	b.WriteString("\r\n")
	b.WriteString(body)
	return b.String()
}

func dialSMTPClient(cfg Config) (*smtp.Client, error) {
	addr := fmt.Sprintf("%s:%d", cfg.SMTPServer, cfg.SMTPPort)
	dialer := &net.Dialer{Timeout: smtpDialTimeout}
	tlsCfg := &tls.Config{
		InsecureSkipVerify: false,
		ServerName:         cfg.SMTPServer,
		MinVersion:         tls.VersionTLS12,
	}

	if cfg.SMTPPort == 465 {
		conn, err := tls.DialWithDialer(dialer, "tcp", addr, tlsCfg)
		if err != nil {
			return nil, fmt.Errorf("TLS 连接失败: %w", err)
		}
		_ = conn.SetDeadline(time.Now().Add(smtpOpTimeout))
		client, err := smtp.NewClient(conn, cfg.SMTPServer)
		if err != nil {
			_ = conn.Close()
			return nil, fmt.Errorf("创建 SMTP 客户端失败: %w", err)
		}
		return client, nil
	}

	conn, err := dialer.Dial("tcp", addr)
	if err != nil {
		return nil, fmt.Errorf("TCP 连接失败: %w", err)
	}
	_ = conn.SetDeadline(time.Now().Add(smtpOpTimeout))
	client, err := smtp.NewClient(conn, cfg.SMTPServer)
	if err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("创建 SMTP 客户端失败: %w", err)
	}
	if ok, _ := client.Extension("STARTTLS"); ok {
		if err := client.StartTLS(tlsCfg); err != nil {
			_ = client.Close()
			return nil, fmt.Errorf("STARTTLS 升级失败: %w", err)
		}
	}
	return client, nil
}

func sendEmail(subject, body string) error {
	configLock.RLock()
	cfg := config
	configLock.RUnlock()

	if cfg.SMTPServer == "" || cfg.SMTPPort <= 0 || cfg.SMTPUser == "" || cfg.ToEmail == "" {
		return errors.New("SMTP 配置不完整，请先配置服务器、端口、发件人与收件人")
	}

	log.Printf("[邮件] 准备发送 - 主题: %s, 收件人: %s, 服务器: %s:%d",
		sanitizeHeaderValue(subject), sanitizeHeaderValue(cfg.ToEmail), cfg.SMTPServer, cfg.SMTPPort)

	msg := buildEmailMessage(cfg, subject, body)

	client, err := dialSMTPClient(cfg)
	if err != nil {
		return err
	}
	defer client.Quit()

	if cfg.SMTPPass != "" {
		auth := smtp.PlainAuth("", cfg.SMTPUser, cfg.SMTPPass, cfg.SMTPServer)
		if err := client.Auth(auth); err != nil {
			return fmt.Errorf("认证失败: %w", err)
		}
	}

	if err := client.Mail(sanitizeHeaderValue(cfg.SMTPUser)); err != nil {
		return fmt.Errorf("发件人设置失败: %w", err)
	}
	if err := client.Rcpt(sanitizeHeaderValue(cfg.ToEmail)); err != nil {
		return fmt.Errorf("收件人设置失败: %w", err)
	}

	w, err := client.Data()
	if err != nil {
		return fmt.Errorf("写入数据失败: %w", err)
	}
	if _, err := w.Write([]byte(msg)); err != nil {
		_ = w.Close()
		return fmt.Errorf("发送内容失败: %w", err)
	}
	if err := w.Close(); err != nil {
		return fmt.Errorf("提交邮件内容失败: %w", err)
	}

	log.Printf("[邮件] 发送成功 ✓ - 主题: %s, 收件人: %s", sanitizeHeaderValue(subject), sanitizeHeaderValue(cfg.ToEmail))
	return nil
}

// ---------------- 鉴权与 HTTP API ----------------

func checkAuth(r *http.Request) bool {
	if apiToken == "" {
		return true
	}
	got := r.Header.Get("X-API-Token")
	if got == "" {
		auth := r.Header.Get("Authorization")
		if strings.HasPrefix(auth, "Bearer ") {
			got = strings.TrimPrefix(auth, "Bearer ")
		}
	}
	return subtle.ConstantTimeCompare([]byte(got), []byte(apiToken)) == 1
}

func requireAuth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !checkAuth(r) {
			http.Error(w, "Unauthorized", http.StatusUnauthorized)
			return
		}
		next(w, r)
	}
}

func healthzHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write([]byte(`{"status":"ok"}`))
}

func notifyHandler(w http.ResponseWriter, r *http.Request) {
	log.Printf("[API] 收到通知请求 - 来源: %s", r.RemoteAddr)

	if r.Method != http.MethodPost {
		http.Error(w, "Only POST allowed", http.StatusMethodNotAllowed)
		return
	}

	r.Body = http.MaxBytesReader(w, r.Body, maxBodyBytes)
	var notif Notification
	if err := json.NewDecoder(r.Body).Decode(&notif); err != nil {
		log.Printf("[API] 请求解析失败: %v", err)
		http.Error(w, "Invalid request", http.StatusBadRequest)
		return
	}

	if notif.Title == "" {
		notif.Title = "通知"
	}
	if notif.Message == "" {
		notif.Message = "无内容"
	}

	log.Printf("[API] 处理通知 - 标题: %s, 内容长度: %d 字符", sanitizeHeaderValue(notif.Title), len(notif.Message))

	if err := sendEmail(notif.Title, notif.Message); err != nil {
		log.Printf("[API] 邮件发送失败 ✗ - 错误: %v", err)
		http.Error(w, "发送邮件失败: "+err.Error(), http.StatusInternalServerError)
		return
	}

	log.Printf("[API] 通知处理成功 ✓")
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write([]byte(`{"status": "ok"}`))
}

func configHandler(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		log.Printf("[API] 获取配置请求 - 来源: %s", r.RemoteAddr)
		configLock.RLock()
		pub := PublicConfig{
			SMTPServer:  config.SMTPServer,
			SMTPPort:    config.SMTPPort,
			SMTPUser:    config.SMTPUser,
			SMTPPass:    "",
			HasPassword: config.SMTPPass != "",
			SenderName:  config.SenderName,
			ToEmail:     config.ToEmail,
		}
		configLock.RUnlock()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(pub)

	case http.MethodPost:
		log.Printf("[API] 更新配置请求 - 来源: %s", r.RemoteAddr)
		r.Body = http.MaxBytesReader(w, r.Body, maxBodyBytes)
		var newConfig Config
		if err := json.NewDecoder(r.Body).Decode(&newConfig); err != nil {
			log.Printf("[API] 配置解析失败: %v", err)
			http.Error(w, "Invalid config", http.StatusBadRequest)
			return
		}
		if newConfig.SMTPPort < 1 || newConfig.SMTPPort > 65535 {
			http.Error(w, "Invalid smtp_port", http.StatusBadRequest)
			return
		}

		configLock.Lock()
		oldServer := config.SMTPServer
		if newConfig.SMTPPass == "" {
			newConfig.SMTPPass = config.SMTPPass
		}
		config = newConfig
		cfgCopy := config
		configLock.Unlock()

		log.Printf("[API] 配置已更新 - 旧服务器: %s, 新服务器: %s:%d",
			oldServer, cfgCopy.SMTPServer, cfgCopy.SMTPPort)
		if err := saveConfig(cfgCopy); err != nil {
			log.Printf("[错误] 保存配置失败: %v", err)
			http.Error(w, "保存配置失败", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"status": "saved"}`))

	default:
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
	}
}

// ---------------- Main ----------------

func newMux() *http.ServeMux {
	mux := http.NewServeMux()
	mux.Handle("/", http.FileServer(http.Dir("static")))
	mux.HandleFunc("/healthz", healthzHandler)
	mux.HandleFunc("/api/config", requireAuth(configHandler))
	mux.HandleFunc("/notify", requireAuth(notifyHandler))
	return mux
}

func main() {
	log.SetFlags(log.LstdFlags | log.Lmsgprefix)
	apiToken = strings.TrimSpace(os.Getenv("API_TOKEN"))
	if p := strings.TrimSpace(os.Getenv("CONFIG_FILE")); p != "" {
		configFile = p
	}

	log.Println("========================================")
	log.Println("  min-notify 邮件通知服务")
	log.Printf("  启动时间: %s", time.Now().Format("2006-01-02 15:04:05"))
	if apiToken != "" {
		log.Println("  接口鉴权: 已启用 (API_TOKEN)")
	} else {
		log.Println("  接口鉴权: 未启用 (建议设置 API_TOKEN)")
	}
	log.Println("========================================")

	if err := loadConfig(); err != nil {
		log.Fatalf("[错误] 初始化配置失败: %v", err)
	}

	addr := ":5001"
	if p := strings.TrimSpace(os.Getenv("PORT")); p != "" {
		addr = ":" + p
	}

	srv := &http.Server{
		Addr:              addr,
		Handler:           newMux(),
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       15 * time.Second,
		WriteTimeout:      35 * time.Second,
		IdleTimeout:       60 * time.Second,
	}

	log.Printf("[系统] HTTP 服务器启动成功，监听 %s", addr)
	if err := srv.ListenAndServe(); err != nil {
		log.Fatalf("[错误] 服务器启动失败: %v", err)
	}
}
