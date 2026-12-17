package syncer

import (
	"context"
	"crypto/tls"
	"fmt"
	"net"
	"net/smtp"
	"strings"
	"time"

	"imap-sync/config"
	"imap-sync/internal/i18n"
	"imap-sync/internal/model"
	"imap-sync/logger"
)

const defaultSMTPDeadline = 10 * time.Second

type Notifier interface {
	NotifyTask(ctx context.Context, task *model.Task, result SyncResult) error
}

type SMTPNotifier struct {
	Config   *config.EmailConfig
	Language string
	Timeout  time.Duration
}

func NewSMTPNotifier() *SMTPNotifier {
	return &SMTPNotifier{
		Timeout: defaultSMTPDeadline,
	}
}

func SanitizeHeaderValue(s string) string {
	replacer := strings.NewReplacer("\r", "", "\n", "", "\x00", "")
	return strings.TrimSpace(replacer.Replace(s))
}

func sanitizeRecipients(recipients []string) []string {
	if len(recipients) == 0 {
		return nil
	}
	out := make([]string, 0, len(recipients))
	seen := make(map[string]struct{}, len(recipients))
	for _, r := range recipients {
		clean := SanitizeHeaderValue(r)
		if clean == "" || !strings.Contains(clean, "@") {
			continue
		}
		if strings.ContainsAny(clean, ",;<>\" ") {
			continue
		}
		if _, dup := seen[clean]; dup {
			continue
		}
		seen[clean] = struct{}{}
		out = append(out, clean)
	}
	return out
}

func BuildNotificationMessage(from string, to []string, subject, body string) []byte {
	cleanFrom := SanitizeHeaderValue(from)
	cleanSubject := SanitizeHeaderValue(subject)
	cleanTo := make([]string, 0, len(to))
	for _, r := range to {
		if c := SanitizeHeaderValue(r); c != "" {
			cleanTo = append(cleanTo, c)
		}
	}

	msg := "From: " + cleanFrom + "\r\n" +
		"To: " + strings.Join(cleanTo, ", ") + "\r\n" +
		"Subject: " + cleanSubject + "\r\n" +
		"MIME-Version: 1.0\r\n" +
		"Content-Type: text/plain; charset=UTF-8\r\n\r\n" +
		body + "\r\n"
	return []byte(msg)
}

func (n *SMTPNotifier) emailConfig() config.EmailConfig {
	if n != nil && n.Config != nil {
		return *n.Config
	}
	return config.Conf.Email
}

func (n *SMTPNotifier) lang() string {
	if n != nil && n.Language != "" {
		return n.Language
	}
	return config.Conf.Language
}

func (n *SMTPNotifier) timeout() time.Duration {
	if n != nil && n.Timeout > 0 {
		return n.Timeout
	}
	return defaultSMTPDeadline
}

func (n *SMTPNotifier) NotifyTask(ctx context.Context, task *model.Task, result SyncResult) error {
	if task == nil {
		return nil
	}
	if result.Status != model.TaskStatusDone && result.Status != model.TaskStatusError {
		return nil
	}

	cfg := n.emailConfig()
	host := SanitizeHeaderValue(cfg.SMTPHost)
	if host == "" || strings.EqualFold(host, "smtp.example.com") {
		return nil
	}

	recipients := sanitizeRecipients([]string{task.SourceAccount, task.DestinationAccount})
	if len(recipients) == 0 {
		return nil
	}

	port := SanitizeHeaderValue(cfg.SMTPPort)
	if port == "" {
		port = "587"
	}

	from := SanitizeHeaderValue(cfg.SMTPFrom)
	if from == "" {
		from = SanitizeHeaderValue(cfg.SMTPUser)
	}
	if from == "" {
		from = "noreply@localhost"
	}

	lang := i18n.NormalizeLang(n.lang())
	var subject, body string
	if result.Status == model.TaskStatusDone {
		subject = i18n.T(lang, "notify.success_subject") + " - " + SanitizeHeaderValue(task.SourceAccount)
		body = fmt.Sprintf("%s\n\n%s -> %s\nMessages: %d\n",
			i18n.T(lang, "notify.success_body"),
			SanitizeHeaderValue(task.SourceAccount),
			SanitizeHeaderValue(task.DestinationAccount),
			result.MessagesCopied,
		)
	} else {
		subject = i18n.T(lang, "notify.fail_subject") + " - " + SanitizeHeaderValue(task.SourceAccount)
		body = fmt.Sprintf("%s\n\n%s -> %s\n%s: %s\n%s: %s\n",
			i18n.T(lang, "notify.fail_body"),
			SanitizeHeaderValue(task.SourceAccount),
			SanitizeHeaderValue(task.DestinationAccount),
			i18n.T(lang, "index.error_detail_label"),
			result.ErrorDetail,
			i18n.T(lang, "index.error_hint_label"),
			result.ErrorHint,
		)
	}

	payload := BuildNotificationMessage(from, recipients, subject, body)
	if err := n.sendMail(ctx, host, port, cfg.SMTPUser, cfg.SMTPPassword, from, recipients, payload); err != nil {
		logger.Log.Warnf("SMTP notification failed for task %d: %v", task.ID, err)
		return err
	}
	return nil
}

func (n *SMTPNotifier) sendMail(ctx context.Context, host, port, user, pass, from string, to []string, msg []byte) error {
	deadlineDuration := n.timeout()
	addr := net.JoinHostPort(host, port)
	dialer := &net.Dialer{Timeout: deadlineDuration}

	var (
		conn net.Conn
		err  error
	)
	if port == "465" {
		tlsDialer := &tls.Dialer{
			NetDialer: dialer,
			Config: &tls.Config{
				ServerName: host,
				MinVersion: tls.VersionTLS12,
			},
		}
		conn, err = tlsDialer.DialContext(ctx, "tcp", addr)
	} else {
		conn, err = dialer.DialContext(ctx, "tcp", addr)
	}
	if err != nil {
		return fmt.Errorf("smtp dial %s: %w", addr, err)
	}
	defer func() { _ = conn.Close() }()

	if err := conn.SetDeadline(time.Now().Add(deadlineDuration)); err != nil {
		return fmt.Errorf("smtp set deadline: %w", err)
	}

	client, err := smtp.NewClient(conn, host)
	if err != nil {
		return fmt.Errorf("smtp client: %w", err)
	}
	defer func() { _ = client.Close() }()

	if port != "465" {
		if ok, _ := client.Extension("STARTTLS"); ok {
			tlsCfg := &tls.Config{
				ServerName: host,
				MinVersion: tls.VersionTLS12,
			}
			if err := client.StartTLS(tlsCfg); err != nil {
				return fmt.Errorf("smtp starttls: %w", err)
			}
		}
	}

	if user != "" || pass != "" {
		if ok, _ := client.Extension("AUTH"); ok {
			auth := smtp.PlainAuth("", user, pass, host)
			if err := client.Auth(auth); err != nil {
				return fmt.Errorf("smtp auth: %w", err)
			}
		}
	}

	if err := client.Mail(from); err != nil {
		return fmt.Errorf("smtp MAIL FROM: %w", err)
	}
	for _, rcpt := range to {
		if err := client.Rcpt(rcpt); err != nil {
			return fmt.Errorf("smtp RCPT TO %s: %w", rcpt, err)
		}
	}

	w, err := client.Data()
	if err != nil {
		return fmt.Errorf("smtp DATA: %w", err)
	}
	if _, err := w.Write(msg); err != nil {
		_ = w.Close()
		return fmt.Errorf("smtp write: %w", err)
	}
	if err := w.Close(); err != nil {
		return fmt.Errorf("smtp data close: %w", err)
	}

	return client.Quit()
}
