package main

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"crypto/tls"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"log"
	"math/big"
	"net"
	"net/http"
	"net/mail"
	"net/smtp"
	"os"
	"strconv"
	"strings"
	"time"
)

const (
	resetCodeLifetime = 10 * time.Minute
	resetCodeCooldown = time.Minute
	resetCodeMaxTries = 5
)

func sendPasswordResetCodeEmail(_ context.Context, recipient, code string) error {
	host := strings.TrimSpace(os.Getenv("ICARE_SMTP_HOST"))
	port := strings.TrimSpace(os.Getenv("ICARE_SMTP_PORT"))
	username := os.Getenv("ICARE_SMTP_USERNAME")
	password := os.Getenv("ICARE_SMTP_PASSWORD")
	from := strings.TrimSpace(os.Getenv("ICARE_SMTP_FROM"))
	if host == "" || from == "" {
		return errors.New("ICARE_SMTP_HOST and ICARE_SMTP_FROM are required")
	}
	if port == "" {
		port = "587"
	}
	if _, err := strconv.Atoi(port); err != nil {
		return errors.New("ICARE_SMTP_PORT must be a port number")
	}
	fromAddress, err := mail.ParseAddress(from)
	if err != nil || fromAddress.Address == "" {
		return errors.New("ICARE_SMTP_FROM must be a valid email address")
	}
	toAddress, err := mail.ParseAddress(recipient)
	if err != nil {
		return errors.New("password reset recipient is invalid")
	}
	address := net.JoinHostPort(host, port)
	connection, err := net.DialTimeout("tcp", address, 10*time.Second)
	if err != nil {
		return fmt.Errorf("connect to SMTP server: %w", err)
	}
	defer connection.Close()
	_ = connection.SetDeadline(time.Now().Add(15 * time.Second))
	client, err := smtp.NewClient(connection, host)
	if err != nil {
		return fmt.Errorf("open SMTP session: %w", err)
	}
	defer client.Close()
	if ok, _ := client.Extension("STARTTLS"); !ok {
		return errors.New("SMTP server must support STARTTLS")
	}
	if err := client.StartTLS(&tls.Config{ServerName: host, MinVersion: tls.VersionTLS12}); err != nil {
		return fmt.Errorf("start SMTP TLS: %w", err)
	}
	if username != "" || password != "" {
		if username == "" || password == "" {
			return errors.New("both ICARE_SMTP_USERNAME and ICARE_SMTP_PASSWORD are required")
		}
		if err := client.Auth(smtp.PlainAuth("", username, password, host)); err != nil {
			return fmt.Errorf("authenticate to SMTP server: %w", err)
		}
	}
	if err := client.Mail(fromAddress.Address); err != nil {
		return fmt.Errorf("set SMTP sender: %w", err)
	}
	if err := client.Rcpt(toAddress.Address); err != nil {
		return fmt.Errorf("set SMTP recipient: %w", err)
	}
	writer, err := client.Data()
	if err != nil {
		return fmt.Errorf("open SMTP message: %w", err)
	}
	message := fmt.Sprintf(
		"From: %s\r\nTo: %s\r\nSubject: Kode reset kata sandi iCare\r\nMIME-Version: 1.0\r\nContent-Type: text/plain; charset=UTF-8\r\n\r\nKode verifikasi reset kata sandi iCare Anda: %s\r\nKode berlaku selama 10 menit. Jangan bagikan kode ini kepada siapa pun.\r\n",
		fromAddress.String(), toAddress.String(), code,
	)
	if _, err := io.WriteString(writer, message); err != nil {
		_ = writer.Close()
		return fmt.Errorf("write SMTP message: %w", err)
	}
	if err := writer.Close(); err != nil {
		return fmt.Errorf("send SMTP message: %w", err)
	}
	return client.Quit()
}

func (a *App) forgotPasswordPage(w http.ResponseWriter, r *http.Request) {
	data := PageData{Title: "Lupa kata sandi", IsAuth: true}
	if r.URL.Query().Get("updated") == "true" {
		data.ResetNotice = "Kata sandi berhasil diubah. Silakan masuk dengan kata sandi baru."
	}
	a.render(w, "forgot_password", data)
}

func (a *App) pendingPage(w http.ResponseWriter, _ *http.Request) {
	a.render(w, "pending", PageData{Title: "Menunggu persetujuan", IsAuth: true})
}

func (a *App) requestPasswordReset(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		http.Error(w, "Form tidak dapat dibaca.", http.StatusBadRequest)
		return
	}
	email := normalizeEmail(r.FormValue("email"))
	data := PageData{Title: "Lupa kata sandi", IsAuth: true, ResetEmail: email}
	if !validEmail(email) {
		data.ResetError = "Masukkan alamat email yang valid."
		a.render(w, "forgot_password", data)
		return
	}
	if a.firebaseAdmin == nil {
		data.ResetError = "Reset kata sandi belum aktif: konfigurasi Firebase Admin belum tersedia."
		a.render(w, "forgot_password", data)
		return
	}
	if a.userFirebase == nil {
		data.ResetError = "Layanan akun Firebase belum tersedia. Coba lagi nanti."
		a.render(w, "forgot_password", data)
		return
	}
	profiles, err := a.userFirebase.listUserProfiles(r.Context())
	if err != nil {
		log.Printf("find Firebase account for password reset: %v", err)
		http.Error(w, "Akun Firebase tidak dapat diperiksa.", http.StatusBadGateway)
		return
	}
	var profile *firebaseUserProfile
	for index := range profiles {
		if normalizeEmail(profiles[index].Email) == email {
			profile = &profiles[index]
			break
		}
	}
	data.ResetStep = true
	data.ResetNotice = "Jika alamat email terdaftar, kode verifikasi akan dikirim. Periksa kotak masuk Anda."
	if profile == nil {
		a.render(w, "forgot_password", data)
		return
	}
	now := time.Now()
	resetTx, err := a.db.BeginTx(r.Context(), nil)
	if err != nil {
		http.Error(w, "Permintaan reset kata sandi tidak dapat diproses.", http.StatusInternalServerError)
		return
	}
	defer resetTx.Rollback()
	var issuedAt int64
	err = resetTx.QueryRowContext(r.Context(),
		"SELECT issued_at_ms FROM password_reset_codes WHERE email = ?", email,
	).Scan(&issuedAt)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		log.Printf("read password reset cooldown for %q: %v", email, err)
		http.Error(w, "Permintaan reset kata sandi tidak dapat diproses.", http.StatusInternalServerError)
		return
	}
	if err == nil && now.UnixMilli()-issuedAt < resetCodeCooldown.Milliseconds() {
		if err := resetTx.Rollback(); err != nil {
			log.Printf("release password reset cooldown transaction for %q: %v", email, err)
		}
		a.render(w, "forgot_password", data)
		return
	}
	if a.otpEmailSender == nil {
		if err := resetTx.Rollback(); err != nil {
			log.Printf("release password reset transaction for %q: %v", email, err)
		}
		data.ResetStep = false
		data.ResetError = "Layanan email belum dikonfigurasi untuk pengiriman kode."
		a.render(w, "forgot_password", data)
		return
	}
	randomValue, err := rand.Int(rand.Reader, big.NewInt(1_000_000))
	if err != nil {
		http.Error(w, "Kode verifikasi tidak dapat dibuat.", http.StatusInternalServerError)
		return
	}
	code := fmt.Sprintf("%06d", randomValue.Int64())
	salt := make([]byte, 16)
	if _, err := rand.Read(salt); err != nil {
		http.Error(w, "Kode verifikasi tidak dapat dibuat.", http.StatusInternalServerError)
		return
	}
	hash := pbkdf2SHA256([]byte(code), salt, passwordRounds, 32)
	if _, err := resetTx.ExecContext(r.Context(),
		`INSERT INTO password_reset_codes
			(email, firebase_uid, code_salt, code_hash, expires_at_ms, issued_at_ms, attempts)
			VALUES (?, ?, ?, ?, ?, ?, 0)
			ON CONFLICT(email) DO UPDATE SET
				firebase_uid = excluded.firebase_uid,
				code_salt = excluded.code_salt,
				code_hash = excluded.code_hash,
				expires_at_ms = excluded.expires_at_ms,
				issued_at_ms = excluded.issued_at_ms,
				attempts = 0`,
		email, profile.UID, salt, hash, now.Add(resetCodeLifetime).UnixMilli(), now.UnixMilli(),
	); err != nil {
		log.Printf("store password reset code for %q: %v", email, err)
		http.Error(w, "Kode verifikasi tidak dapat disimpan.", http.StatusInternalServerError)
		return
	}
	if err := resetTx.Commit(); err != nil {
		log.Printf("commit password reset code for %q: %v", email, err)
		http.Error(w, "Kode verifikasi tidak dapat disimpan.", http.StatusInternalServerError)
		return
	}
	if err := a.otpEmailSender(r.Context(), email, code); err != nil {
		log.Printf("send password reset email to %q: %v", email, err)
		if _, deleteErr := a.db.ExecContext(r.Context(), "DELETE FROM password_reset_codes WHERE email = ?", email); deleteErr != nil {
			log.Printf("invalidate unsent password reset code for %q: %v", email, deleteErr)
		}
		data.ResetStep = false
		data.ResetError = "Kode verifikasi gagal dikirim. Periksa konfigurasi email server atau coba lagi nanti."
		a.render(w, "forgot_password", data)
		return
	}
	a.render(w, "forgot_password", data)
}

func (a *App) resetPassword(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		http.Error(w, "Form tidak dapat dibaca.", http.StatusBadRequest)
		return
	}
	email := normalizeEmail(r.FormValue("email"))
	code := strings.TrimSpace(r.FormValue("code"))
	password := r.FormValue("password")
	confirmation := r.FormValue("password_confirmation")
	data := PageData{
		Title:      "Lupa kata sandi",
		IsAuth:     true,
		ResetEmail: email,
		ResetStep:  true,
	}
	switch {
	case len(code) != 6 || !allDigits(code):
		data.ResetError = "Masukkan kode verifikasi 6 digit."
	case len(password) < 8:
		data.ResetError = "Kata sandi harus memiliki minimal 8 karakter."
	case password != confirmation:
		data.ResetError = "Konfirmasi kata sandi belum cocok."
	case a.firebaseAdmin == nil:
		data.ResetError = "Reset kata sandi belum aktif: konfigurasi Firebase Admin belum tersedia."
	default:
		if err := a.verifyAndResetPassword(r.Context(), email, code, password); err != nil {
			if errors.Is(err, errInvalidResetCode) {
				data.ResetError = "Kode tidak valid, kedaluwarsa, atau sudah digunakan."
			} else {
				log.Printf("reset Firebase password for %q: %v", email, err)
				data.ResetError = "Kata sandi tidak dapat diperbarui ke Firebase. Minta kode baru dan coba lagi."
			}
		} else {
			http.Redirect(w, r, "/login?updated=true", http.StatusSeeOther)
			return
		}
	}
	a.render(w, "forgot_password", data)
}

var errInvalidResetCode = errors.New("password reset code is invalid")

func (a *App) verifyAndResetPassword(ctx context.Context, email, code, password string) error {
	if !validEmail(email) {
		return errInvalidResetCode
	}
	tx, err := a.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin password reset verification: %w", err)
	}
	defer tx.Rollback()
	var uid string
	var salt, expected []byte
	var expiresAt int64
	var attempts int
	err = tx.QueryRowContext(ctx,
		"SELECT firebase_uid, code_salt, code_hash, expires_at_ms, attempts FROM password_reset_codes WHERE email = ?",
		email,
	).Scan(&uid, &salt, &expected, &expiresAt, &attempts)
	if errors.Is(err, sql.ErrNoRows) {
		return errInvalidResetCode
	}
	if err != nil {
		return fmt.Errorf("read password reset code: %w", err)
	}
	if expiresAt < time.Now().UnixMilli() || attempts >= resetCodeMaxTries {
		if _, err := tx.ExecContext(ctx, "DELETE FROM password_reset_codes WHERE email = ?", email); err != nil {
			return fmt.Errorf("expire password reset code: %w", err)
		}
		if err := tx.Commit(); err != nil {
			return fmt.Errorf("save expired password reset code: %w", err)
		}
		return errInvalidResetCode
	}
	actual := pbkdf2SHA256([]byte(code), salt, passwordRounds, len(expected))
	if subtle.ConstantTimeCompare(actual, expected) != 1 {
		_, err = tx.ExecContext(ctx,
			"UPDATE password_reset_codes SET attempts = attempts + 1 WHERE email = ?", email)
		if err != nil {
			return fmt.Errorf("record invalid password reset attempt: %w", err)
		}
		if attempts+1 >= resetCodeMaxTries {
			if _, err := tx.ExecContext(ctx, "DELETE FROM password_reset_codes WHERE email = ?", email); err != nil {
				return fmt.Errorf("remove exhausted password reset code: %w", err)
			}
		}
		if err := tx.Commit(); err != nil {
			return fmt.Errorf("save password reset attempt: %w", err)
		}
		return errInvalidResetCode
	}
	if err := a.firebaseAdmin.updatePassword(ctx, uid, password); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM password_reset_codes WHERE email = ?", email); err != nil {
		return fmt.Errorf("consume password reset code: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit password reset: %w", err)
	}
	return nil
}

func allDigits(value string) bool {
	if value == "" {
		return false
	}
	for _, character := range value {
		if character < '0' || character > '9' {
			return false
		}
	}
	return true
}
