// Copyright 2026 Arctel.net
// SPDX-License-Identifier: AGPL-3.0-only

package push

import (
	pkgmail "Wavelet/pkg/mail"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"html"
	"net"
	"strconv"
)

const defaultEmailSMTPTimeout = 30 * time.Second

func init() {
	Register("email", &EmailPusher{})
}

// EmailPusher 基于 pkg/mail 的 SMTP 邮件推送实现
type EmailPusher struct{}

// Send 发送邮件
func (p *EmailPusher) Send(ctx context.Context, cfg Config, target string, body map[string]any, _ string, ext map[string]any) (string, error) {
	if cfg.URL == "" || cfg.Key == "" || cfg.Secret == "" {
		return "", errors.New("email: SMTP configuration (url, key, secret) is incomplete")
	}
	if target == "" {
		return "", errors.New("email: target email address is required")
	}

	title := bodyTitle(body)
	content := bodyContent(body, "<p><b>%s</b>: %v</p>", "")

	fromName := "System Notification"
	if ext != nil {
		if fn, ok := ext["from_name"].(string); ok && fn != "" {
			fromName = fn
		}
	}

	htmlBody := fmt.Sprintf(`<html><body><h2>%s</h2><div>%s</div></body></html>`, title, content)

	host, portStr, err := net.SplitHostPort(cfg.URL)
	port := 25
	if err != nil {
		host = cfg.URL
	} else if p, err := strconv.Atoi(portStr); err == nil && p > 0 {
		port = p
	}

	mailCfg := pkgmail.Config{
		Host:     host,
		Port:     port,
		Username: cfg.Key,
		Password: cfg.Secret,
		FromName: fromName,
	}

	if err := pkgmail.SendMail(ctx, mailCfg, target, title, htmlBody); err != nil {
		return "", fmt.Errorf("email: send smtp mail failed: %w", err)
	}

	return "", nil
}

func buildEscapedEmailFields(body map[string]any) (title, escapedHTMLContent string) {
	title = defaultTitle
	if t, ok := body["title"].(string); ok && t != "" {
		title = t
	}

	if c, ok := body["content"].(string); ok && c != "" {
		return title, strings.ReplaceAll(html.EscapeString(c), "\n", "<br/>")
	}

	if len(body) > 0 {
		keys := make([]string, 0, len(body))
		for k := range body {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		parts := make([]string, 0, len(keys))
		for _, k := range keys {
			parts = append(parts, fmt.Sprintf("<p><b>%s</b>: %s</p>", html.EscapeString(k), html.EscapeString(fmt.Sprint(body[k]))))
		}
		escapedHTMLContent = strings.Join(parts, "")
	}
	return title, escapedHTMLContent
}

func sendSMTPWithContext(ctx context.Context, addr, host string, auth smtp.Auth, from string, to []string, msg []byte) error {
	dialCtx := ctx
	if _, hasDeadline := ctx.Deadline(); !hasDeadline {
		var cancel context.CancelFunc
		dialCtx, cancel = context.WithTimeout(ctx, defaultEmailSMTPTimeout)
		defer cancel()
	}

	conn, err := (&net.Dialer{Timeout: defaultEmailSMTPTimeout}).DialContext(dialCtx, "tcp", addr)
	if err != nil {
		return err
	}
	if deadline, ok := dialCtx.Deadline(); ok {
		_ = conn.SetDeadline(deadline)
	}

	done := make(chan struct{})
	defer close(done)
	go func() {
		select {
		case <-dialCtx.Done():
			_ = conn.Close()
		case <-done:
		}
	}()

	client, err := smtp.NewClient(conn, host)
	if err != nil {
		_ = conn.Close()
		return err
	}
	defer func() { _ = client.Close() }()

	if ok, _ := client.Extension("STARTTLS"); ok {
		if err := client.StartTLS(&tls.Config{ServerName: host, MinVersion: tls.VersionTLS12}); err != nil {
			return err
		}
	}
	if auth != nil {
		if ok, _ := client.Extension("AUTH"); ok {
			if err := client.Auth(auth); err != nil {
				return err
			}
		}
	}
	if err := client.Mail(from); err != nil {
		return err
	}
	for _, rcpt := range to {
		if err := client.Rcpt(rcpt); err != nil {
			return err
		}
	}
	wc, err := client.Data()
	if err != nil {
		return err
	}
	if _, err := wc.Write(msg); err != nil {
		_ = wc.Close()
		return err
	}
	if err := wc.Close(); err != nil {
		return err
	}
	return client.Quit()
}

// ValidateConfig 校验邮件 SMTP 配置
func (p *EmailPusher) ValidateConfig(cfg Config) error {
	if cfg.URL == "" {
		return errors.New("SMTP host:port is required")
	}
	if cfg.Key == "" {
		return errors.New("SMTP username is required")
	}
	if cfg.Secret == "" {
		return errors.New("SMTP password is required")
	}
	return nil
}
