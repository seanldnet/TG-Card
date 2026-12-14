package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"mime/multipart"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/seanldnet/TG-Card/internal/database"
	"github.com/seanldnet/TG-Card/internal/backupcrypto"
)

const scheduledBackupLastRunKey = "scheduled_backup_last_run_date"
const scheduledBackupLastAttemptKey = "scheduled_backup_last_attempt_at"
const scheduledBackupRetryInterval = 30 * time.Minute

func (a *application) runScheduledBackupScheduler(ctx context.Context) {
	ticker := time.NewTicker(30 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			a.checkScheduledBackup(ctx)
		}
	}
}

func (a *application) checkScheduledBackup(ctx context.Context) {
	raw, err := database.GetSiteSettings(ctx, a.db)
	if err != nil { log.Printf("scheduled backup: load settings: %v", err); return }
	var settings siteSettings
	if err := json.Unmarshal([]byte(raw), &settings); err != nil { log.Printf("scheduled backup: decode settings: %v", err); return }
	if settings.BackupTime == "" { settings.BackupTime = "03:00" }
	if !settings.BackupEnabled { return }
	now := time.Now()
	scheduled, err := time.Parse("15:04", settings.BackupTime)
	if err != nil { log.Printf("scheduled backup: invalid configured time %q", settings.BackupTime); return }
	if now.Hour()*60+now.Minute() < scheduled.Hour()*60+scheduled.Minute() { return }
	date := now.Format("2006-01-02")
	// All replicas run this scheduler. When Redis is configured, a token-owned
	// distributed lease ensures only one replica creates and sends the daily
	// backup. Redis failure is fail-closed; the next scheduler tick retries.
	backupCtx, releaseBackupLease, acquired := a.scheduledBackupLease(ctx)
	if !acquired {
		return
	}
	defer releaseBackupLease()
	lastSuccess, err := database.GetSetting(backupCtx, a.db, a.driver, scheduledBackupLastRunKey)
	if err != nil {
		log.Printf("scheduled backup: load last successful run: %v", err)
		return
	}
	lastAttempt, err := database.GetSetting(backupCtx, a.db, a.driver, scheduledBackupLastAttemptKey)
	if err != nil {
		log.Printf("scheduled backup: load last attempt: %v", err)
		return
	}
	if !scheduledBackupRetryDue(now, lastSuccess, lastAttempt) {
		return
	}
	// Record the attempt separately from the successful run. A failed pg_dump or
	// Telegram upload must remain retryable instead of suppressing backups all day.
	attemptedAt := time.Now().UTC().Format(time.RFC3339Nano)
	if err := database.SaveSettings(backupCtx, a.db, a.driver, map[string]string{scheduledBackupLastAttemptKey: attemptedAt}); err != nil {
		log.Printf("scheduled backup: persist attempt timestamp: %v", err)
		return
	}
	if err := a.createAndDeliverBackup(backupCtx, settings, date); err != nil {
		log.Printf("scheduled backup failed for %s: %v", date, err)
		_ = a.sendOwnerText(ctx, settings.TelegramOwnerID, "TG-Card 每日备份失败（"+date+"），系统将在重试间隔后自动重试：\n"+err.Error())
		return
	}
	if err := database.SaveSettings(ctx, a.db, a.driver, map[string]string{
		scheduledBackupLastRunKey: date,
		scheduledBackupLastAttemptKey: "",
	}); err != nil {
		log.Printf("scheduled backup delivered but success state could not be persisted for %s: %v", date, err)
		_ = a.sendOwnerText(ctx, settings.TelegramOwnerID, "TG-Card 每日备份已发送，但成功状态写入数据库失败；请检查备份记录，避免重复投递。")
		return
	}
	log.Printf("scheduled backup delivered to Owner for %s", date)
}



func (a *application) scheduledBackupLease(ctx context.Context) (context.Context, func(), bool) {
	if a.redisLimiter == nil {
		// Without Redis the deployment is operating in single-instance mode;
		// preserve the existing local scheduler behavior.
		return ctx, func() {}, true
	}
	token, acquired, err := a.redisLimiter.AcquireLease(ctx, "scheduled-backup", 5*time.Minute)
	if err != nil {
		log.Printf("scheduled backup: acquire distributed lease: %v", err)
		return nil, nil, false
	}
	if !acquired {
		return nil, nil, false
	}
	leaseCtx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		ticker := time.NewTicker(time.Minute)
		defer ticker.Stop()
		for {
			select {
			case <-leaseCtx.Done():
				return
			case <-ticker.C:
				renewCtx, renewCancel := context.WithTimeout(leaseCtx, 5*time.Second)
				renewed, renewErr := a.redisLimiter.RenewLease(renewCtx, "scheduled-backup", token, 5*time.Minute)
				renewCancel()
				if renewErr != nil || !renewed {
					log.Printf("scheduled backup: distributed lease renewal failed; aborting this attempt: %v", renewErr)
					cancel()
					return
				}
			}
		}
	}()
	release := func() {
		cancel()
		<-done
		releaseCtx, releaseCancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer releaseCancel()
		if err := a.redisLimiter.ReleaseLease(releaseCtx, "scheduled-backup", token); err != nil {
			log.Printf("scheduled backup: release distributed lease: %v", err)
		}
	}
	return leaseCtx, release, true
}

// scheduledBackupRetryDue separates the last successful backup date from the last
// attempt. Failures are retried after a bounded delay; success suppresses further
// attempts for the local calendar day.
func scheduledBackupRetryDue(now time.Time, lastSuccessDate, lastAttemptAt string) bool {
	if lastSuccessDate == now.Format("2006-01-02") {
		return false
	}
	if strings.TrimSpace(lastAttemptAt) != "" {
		attemptedAt, err := time.Parse(time.RFC3339Nano, lastAttemptAt)
		if err == nil && now.Sub(attemptedAt) < scheduledBackupRetryInterval {
			return false
		}
	}
	return true
}

func (a *application) createAndDeliverBackup(ctx context.Context, settings siteSettings, date string) error {
	if a.driver != "postgres" { return fmt.Errorf("scheduled backup currently requires PostgreSQL; configured driver is %q", a.driver) }
	dsn := strings.TrimSpace(os.Getenv("DATABASE_URL"))
	if dsn == "" { return fmt.Errorf("DATABASE_URL is not configured") }
	u, err := url.Parse(dsn); if err != nil { return fmt.Errorf("parse database URL: %w", err) }
	passphrase, err := resolveScheduledBackupPassphrase(settings, a.secrets.Decrypt, os.Getenv("BACKUP_ENCRYPTION_PASSPHRASE"))
	if err != nil { return err }
	tmp, err := os.MkdirTemp("", "tg-card-backup-*"); if err != nil { return err }
	defer os.RemoveAll(tmp)
	dumpPath := filepath.Join(tmp, "database.dump")
	cmd := exec.CommandContext(ctx, "pg_dump", "--no-owner", "--no-acl", "--format=custom", "--file", dumpPath)
	cmd.Env = append(os.Environ(), "PGHOST="+u.Hostname(), "PGDATABASE="+strings.TrimPrefix(u.Path, "/"), "PGUSER="+u.User.Username(), "PGPASSWORD="+passwordFromURL(u), "PGPORT="+portFromURL(u), "PGSSLMODE="+sslModeFromURL(u))
	if output, err := cmd.CombinedOutput(); err != nil { return fmt.Errorf("pg_dump failed: %w: %s", err, strings.TrimSpace(string(output))) }
	archivePath := filepath.Join(tmp, "tg-card-backup-"+date+".tar.gz")
	if err := writeBackupArchive(archivePath, dumpPath, a.dataDir); err != nil { return err }
	if err := os.Remove(dumpPath); err != nil { return fmt.Errorf("remove plaintext database dump: %w", err) }
	encryptedPath := archivePath + ".age"
	if err := backupcrypto.EncryptFile(archivePath, encryptedPath, passphrase); err != nil { return err }
	if err := os.Remove(archivePath); err != nil { return fmt.Errorf("remove plaintext backup archive: %w", err) }
	file, err := os.Open(encryptedPath); if err != nil { return err }
	defer file.Close()
	hash := sha256.New()
	if _, err := io.Copy(hash, file); err != nil { return err }
	checksum := hex.EncodeToString(hash.Sum(nil))
	if _, err := file.Seek(0, io.SeekStart); err != nil { return err }
	caption := fmt.Sprintf("TG-Card 每日加密备份（age）\n日期：%s\n内容：PostgreSQL 数据库 + 应用持久化文件\nSHA-256（密文）：%s", date, checksum)
	return a.sendOwnerDocument(ctx, settings.TelegramOwnerID, encryptedPath, caption)
}

func resolveScheduledBackupPassphrase(settings siteSettings, decrypt func(string) (string, error), environmentPassphrase string) (string, error) {
	passphrase := environmentPassphrase
	if settings.BackupEncryptionPassphraseCiphertext != "" {
		var err error
		passphrase, err = decrypt(settings.BackupEncryptionPassphraseCiphertext)
		if err != nil { return "", fmt.Errorf("decrypt configured backup encryption key: %w", err) }
	}
	if err := backupcrypto.ValidatePassphrase(passphrase); err != nil { return "", err }
	return passphrase, nil
}

func passwordFromURL(u *url.URL) string { if u.User == nil { return "" }; p, _ := u.User.Password(); return p }
func portFromURL(u *url.URL) string { if p := u.Port(); p != "" { return p }; return "5432" }
func sslModeFromURL(u *url.URL) string { if s := u.Query().Get("sslmode"); s != "" { return s }; return "prefer" }

func writeBackupArchive(destination, dumpPath, dataDir string) (retErr error) {
	out, err := os.Create(destination)
	if err != nil {
		return err
	}
	defer func() {
		if err := out.Close(); err != nil && retErr == nil {
			retErr = fmt.Errorf("close backup archive: %w", err)
		}
	}()

	gz := gzip.NewWriter(out)
	defer func() {
		if err := gz.Close(); err != nil && retErr == nil {
			retErr = fmt.Errorf("finalize gzip backup archive: %w", err)
		}
	}()

	tw := tar.NewWriter(gz)
	defer func() {
		if err := tw.Close(); err != nil && retErr == nil {
			retErr = fmt.Errorf("finalize tar backup archive: %w", err)
		}
	}()

	addFile := func(path, name string) error {
		info, err := os.Stat(path)
		if err != nil {
			return err
		}
		header, err := tar.FileInfoHeader(info, "")
		if err != nil {
			return err
		}
		header.Name = name
		if err := tw.WriteHeader(header); err != nil {
			return err
		}
		f, err := os.Open(path)
		if err != nil {
			return err
		}
		defer f.Close()
		_, err = io.Copy(tw, f)
		return err
	}

	if err := addFile(dumpPath, "database.dump"); err != nil {
		return err
	}
	if dataDir != "" {
		err := filepath.Walk(dataDir, func(path string, info os.FileInfo, walkErr error) error {
			if walkErr != nil {
				return walkErr
			}
			if path == dataDir {
				return nil
			}
			rel, err := filepath.Rel(dataDir, path)
			if err != nil {
				return err
			}
			name := filepath.ToSlash(filepath.Join("data", rel))
			header, err := tar.FileInfoHeader(info, "")
			if err != nil {
				return err
			}
			header.Name = name
			if err := tw.WriteHeader(header); err != nil {
				return err
			}
			if info.IsDir() {
				return nil
			}
			f, err := os.Open(path)
			if err != nil {
				return err
			}
			defer f.Close()
			_, err = io.Copy(tw, f)
			return err
		})
		if err != nil {
			return err
		}
	}
	return nil
}

func (a *application) sendOwnerText(ctx context.Context, ownerID, message string) error {
	if strings.TrimSpace(ownerID) == "" { return fmt.Errorf("Telegram Owner ID is not configured") }
	bots, err := database.ListBots(ctx, a.db); if err != nil { return err }
	for _, bot := range bots {
		if bot.Status != 1 { continue }
		token, err := a.secrets.Decrypt(bot.TokenCiphertext); if err != nil { continue }
		payload, _ := json.Marshal(map[string]string{"chat_id": ownerID, "text": message})
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://api.telegram.org/bot"+token+"/sendMessage", bytes.NewReader(payload)); if err != nil { continue }
		req.Header.Set("Content-Type", "application/json")
		resp, err := (&http.Client{Timeout: 20*time.Second}).Do(req); if err != nil { continue }
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20)); resp.Body.Close()
		var result struct { OK bool `json:"ok"` }
		_ = json.Unmarshal(body, &result)
		if resp.StatusCode == http.StatusOK && result.OK { return nil }
	}
	return fmt.Errorf("no active Telegram bot could deliver a message to Owner")
}

func (a *application) sendOwnerDocument(ctx context.Context, ownerID, path, caption string) error {
	if strings.TrimSpace(ownerID) == "" { return fmt.Errorf("Telegram Owner ID is not configured") }
	bots, err := database.ListBots(ctx, a.db); if err != nil { return err }
	for _, bot := range bots {
		if bot.Status != 1 { continue }
		token, err := a.secrets.Decrypt(bot.TokenCiphertext); if err != nil { continue }
		var body bytes.Buffer
		writer := multipart.NewWriter(&body)
		_ = writer.WriteField("chat_id", ownerID)
		_ = writer.WriteField("caption", caption)
		part, err := writer.CreateFormFile("document", filepath.Base(path)); if err != nil { return err }
		file, err := os.Open(path); if err != nil { return err }
		_, copyErr := io.Copy(part, file); file.Close(); if copyErr != nil { return copyErr }
		if err := writer.Close(); err != nil { return err }
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://api.telegram.org/bot"+token+"/sendDocument", &body); if err != nil { continue }
		req.Header.Set("Content-Type", writer.FormDataContentType())
		resp, err := (&http.Client{Timeout: 2*time.Minute}).Do(req); if err != nil { continue }
		responseBody, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20)); resp.Body.Close()
		var result struct { OK bool `json:"ok"`; Description string `json:"description"` }
		_ = json.Unmarshal(responseBody, &result)
		if resp.StatusCode == http.StatusOK && result.OK { return nil }
		log.Printf("Telegram sendDocument rejected: status=%d description=%s", resp.StatusCode, result.Description)
	}
	return fmt.Errorf("no active Telegram bot could deliver the backup document to Owner")
}
