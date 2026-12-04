package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"image"
	"image/png"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

func newTestApp(t *testing.T) *App {
	return newTestAppAtPath(t, ":memory:")
}

func newTestAppAtPath(t *testing.T, path string) *App {
	t.Helper()
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	if err := initializeDatabase(db); err != nil {
		_ = db.Close()
		t.Fatal(err)
	}
	app, err := newAppWithDB(db)
	if err != nil {
		_ = db.Close()
		t.Fatal(err)
	}
	app.userFirebase = newTestUserFirebase(t)
	t.Cleanup(func() { _ = db.Close() })
	return app
}

func TestInitializeDatabaseMigratesProfilePictureColumns(t *testing.T) {
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`CREATE TABLE users (
		email TEXT PRIMARY KEY,
		name TEXT NOT NULL,
		phone TEXT NOT NULL,
		password_salt BLOB NOT NULL,
		password_hash BLOB NOT NULL,
		role TEXT NOT NULL DEFAULT 'user',
		firebase_uid TEXT NOT NULL DEFAULT '',
		created_at TEXT NOT NULL DEFAULT CURRENT_TIMESTAMP
	)`); err != nil {
		t.Fatal(err)
	}
	if err := initializeDatabase(db); err != nil {
		t.Fatal(err)
	}
	for _, column := range []string{"profile_picture", "profile_picture_mime"} {
		var count int
		if err := db.QueryRow("SELECT COUNT(*) FROM pragma_table_info('users') WHERE name = ?", column).Scan(&count); err != nil {
			t.Fatal(err)
		}
		if count != 1 {
			t.Errorf("users.%s migration count = %d, want 1", column, count)
		}
	}
}

func newTestUserFirebase(t *testing.T) *firebaseRTDB {
	t.Helper()
	profiles := make(map[string]firebaseUserProfile)
	approvalEvents := make(map[string]firebaseApprovalEvent)
	var mu sync.Mutex
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("auth") != "test-user-token" {
			http.Error(w, "permission denied", http.StatusUnauthorized)
			return
		}
		parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
		mu.Lock()
		defer mu.Unlock()
		if len(parts) == 1 && parts[0] == "approval_history.json" && r.Method == http.MethodGet {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(approvalEvents)
			return
		}
		if len(parts) == 2 && parts[0] == "approval_history" && strings.HasSuffix(parts[1], ".json") && r.Method == http.MethodPut {
			var event firebaseApprovalEvent
			if err := json.NewDecoder(r.Body).Decode(&event); err != nil {
				http.Error(w, "invalid approval event", http.StatusBadRequest)
				return
			}
			approvalEvents[strings.TrimSuffix(parts[1], ".json")] = event
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(event)
			return
		}
		if len(parts) == 1 && parts[0] == "users.json" && r.Method == http.MethodGet {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(profiles)
			return
		}
		if len(parts) < 2 || parts[0] != "users" {
			http.NotFound(w, r)
			return
		}
		if len(parts) == 2 && strings.HasSuffix(parts[1], ".json") {
			uid := strings.TrimSuffix(parts[1], ".json")
			profile, exists := profiles[uid]
			switch r.Method {
			case http.MethodGet:
				w.Header().Set("Content-Type", "application/json")
				if !exists {
					_, _ = w.Write([]byte("null"))
					return
				}
				_ = json.NewEncoder(w).Encode(profile)
			case http.MethodPut:
				profile = firebaseUserProfile{}
				if err := json.NewDecoder(r.Body).Decode(&profile); err != nil {
					http.Error(w, "invalid profile", http.StatusBadRequest)
					return
				}
				profile.UID = uid
				profiles[uid] = profile
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(profile)
			case http.MethodPatch:
				var fields map[string]any
				if err := json.NewDecoder(r.Body).Decode(&fields); err != nil {
					http.Error(w, "invalid profile update", http.StatusBadRequest)
					return
				}
				if status, ok := fields["approval_status"].(string); ok {
					profile.ApprovalStatus = status
				}
				profiles[uid] = profile
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(profile)
			default:
				http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			}
			return
		}
		if len(parts) == 4 && parts[0] == "users" && parts[2] == "petaks" && strings.HasSuffix(parts[3], ".json") && r.Method == http.MethodPut {
			uid := parts[1]
			profile, exists := profiles[uid]
			if !exists {
				http.NotFound(w, r)
				return
			}
			var plot firebaseUserPlot
			if err := json.NewDecoder(r.Body).Decode(&plot); err != nil {
				http.Error(w, "invalid plot", http.StatusBadRequest)
				return
			}
			if profile.Petaks == nil {
				profile.Petaks = make(map[string]firebaseUserPlot)
			}
			profile.Petaks[strings.TrimSuffix(parts[3], ".json")] = plot
			profiles[uid] = profile
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(plot)
			return
		}
		http.NotFound(w, r)
	}))
	t.Cleanup(server.Close)
	return &firebaseRTDB{
		databaseURL: server.URL,
		authToken:   "test-user-token",
		httpClient:  server.Client(),
	}
}

func seedTestUser(t *testing.T, app *App, token string) {
	t.Helper()
	app.superAdminEmail = "farmer@example.com"
	salt := []byte("test-user-salt")
	hash := pbkdf2SHA256([]byte("test-password"), salt, passwordRounds, 32)
	if _, err := app.db.Exec(
		"INSERT INTO users (email, name, phone, password_salt, password_hash, role, firebase_uid) VALUES (?, ?, ?, ?, ?, ?, ?)",
		"farmer@example.com", "Petani", "08123456789", salt, hash, "super_admin", "test-firebase-uid",
	); err != nil {
		t.Fatal(err)
	}
	if _, err := app.db.Exec("INSERT INTO petaks (user_email, name) VALUES (?, ?)", "farmer@example.com", "Petak A"); err != nil {
		t.Fatal(err)
	}
	app.mu.Lock()
	app.sessions[token] = Session{Email: "farmer@example.com", ExpiresAt: time.Now().Add(time.Hour)}
	app.mu.Unlock()
	if err := app.userFirebase.putUserProfile(context.Background(), firebaseUserProfile{
		UID:    "test-firebase-uid",
		Name:   "Petani",
		Email:  "farmer@example.com",
		Phone:  "08123456789",
		Role:   "super_admin",
		Petaks: map[string]firebaseUserPlot{"Petak A": {}},
	}); err != nil {
		t.Fatal(err)
	}
}

func setTestPlotDevice(t *testing.T, app *App, name, deviceID string) {
	t.Helper()
	if err := app.userFirebase.putUserPlot(context.Background(), "test-firebase-uid", name, deviceID); err != nil {
		t.Fatal(err)
	}
}

func TestPBKDF2SHA256(t *testing.T) {
	got := hex.EncodeToString(pbkdf2SHA256([]byte("password"), []byte("salt"), 1, 32))
	const want = "120fb6cffcf8b32c43e7225256c4f837a86548c92ccc35480805987cb70be17b"
	if got != want {
		t.Fatalf("pbkdf2SHA256() = %s, want %s", got, want)
	}
}

func TestUnauthenticatedDashboardRedirectsToLogin(t *testing.T) {
	app := newTestApp(t)
	response := httptest.NewRecorder()
	app.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/", nil))
	if response.Code != http.StatusSeeOther {
		t.Fatalf("GET / status = %d, want %d", response.Code, http.StatusSeeOther)
	}
	if got := response.Header().Get("Location"); got != "/login" {
		t.Fatalf("GET / redirect = %q, want /login", got)
	}
}

func TestDashboardPetakSelection(t *testing.T) {
	app := newTestApp(t)
	const token = "petak-test-session"
	seedTestUser(t, app, token)
	if err := app.userFirebase.putUserPlot(context.Background(), "test-firebase-uid", "Petak B", "firebase-device-2"); err != nil {
		t.Fatal(err)
	}

	request := httptest.NewRequest(http.MethodGet, "/?petak=Petak+B", nil)
	request.AddCookie(&http.Cookie{Name: sessionCookieName, Value: token})
	response := httptest.NewRecorder()
	app.ServeHTTP(response, request)
	if response.Code != http.StatusOK {
		t.Fatalf("GET /?petak=Petak+B status = %d, want %d", response.Code, http.StatusOK)
	}
	if !strings.Contains(response.Body.String(), "Sawah · Petak B") || !strings.Contains(response.Body.String(), "aria-current=\"page\">Petak B") || !strings.Contains(response.Body.String(), "firebase-device-2") {
		t.Error("dashboard did not render Petak B as the selected petak")
	}
	if !strings.Contains(response.Body.String(), `href="/profile">Manajemen`) {
		t.Error("super-admin management menu is missing")
	}
	if strings.Contains(response.Body.String(), "Notifikasi") || strings.Contains(response.Body.String(), "Pengaturan") {
		t.Error("placeholder menu items should not be shown")
	}

	request = httptest.NewRequest(http.MethodGet, "/profile", nil)
	request.AddCookie(&http.Cookie{Name: sessionCookieName, Value: token})
	response = httptest.NewRecorder()
	app.ServeHTTP(response, request)
	if response.Code != http.StatusOK || !strings.Contains(response.Body.String(), `action="/profile/picture"`) {
		t.Fatal("super-admin profile page did not render profile picture controls")
	}

	request = httptest.NewRequest(http.MethodGet, "/?petak=Petak+D", nil)
	request.AddCookie(&http.Cookie{Name: sessionCookieName, Value: token})
	response = httptest.NewRecorder()
	app.ServeHTTP(response, request)
	if response.Code != http.StatusNotFound {
		t.Fatalf("GET /?petak=Petak+D status = %d, want %d", response.Code, http.StatusNotFound)
	}
}

func TestDashboardWithoutAssignedPlotDoesNotShowLocalFixture(t *testing.T) {
	app := newTestApp(t)
	const token = "unassigned-dashboard-session"
	seedTestUser(t, app, token)
	if err := app.userFirebase.putUserProfile(context.Background(), firebaseUserProfile{
		UID:    "test-firebase-uid",
		Name:   "Petani",
		Email:  "farmer@example.com",
		Role:   "super_admin",
		Petaks: map[string]firebaseUserPlot{},
	}); err != nil {
		t.Fatal(err)
	}

	request := httptest.NewRequest(http.MethodGet, "/", nil)
	request.AddCookie(&http.Cookie{Name: sessionCookieName, Value: token})
	response := httptest.NewRecorder()
	app.ServeHTTP(response, request)
	body := response.Body.String()
	if response.Code != http.StatusOK {
		t.Fatalf("GET / status = %d, want %d", response.Code, http.StatusOK)
	}
	for _, expected := range []string{"Menunggu petak", "Menunggu super admin menambahkan petak"} {
		if !strings.Contains(body, expected) {
			t.Errorf("unassigned dashboard missing %q", expected)
		}
	}
	for _, fixture := range []string{">75 <span>cm</span>", "85 L/mnt", "Nyalakan pompa"} {
		if strings.Contains(body, fixture) {
			t.Errorf("unassigned dashboard displayed local fixture %q", fixture)
		}
	}
}

func TestNewAccountWaitsForApprovalAndCanBeApproved(t *testing.T) {
	app := newTestApp(t)
	seedTestUser(t, app, "admin-approval-session")
	app.superAdminEmail = "farmer@example.com"

	authServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"localId":"pending-user","idToken":"user-token","refreshToken":"refresh","expiresIn":"3600","email":"pending@example.com"}`))
	}))
	defer authServer.Close()
	app.firebase = &firebaseRTDB{
		authBaseURL: authServer.URL,
		apiKey:      "test-api-key",
		httpClient:  authServer.Client(),
	}

	registerForm := url.Values{
		"name":                  {"Petani Baru"},
		"email":                 {"pending@example.com"},
		"phone":                 {"08123456789"},
		"password":              {"password123"},
		"password_confirmation": {"password123"},
		"terms":                 {"on"},
	}
	registerRequest := httptest.NewRequest(http.MethodPost, "/register", strings.NewReader(registerForm.Encode()))
	registerRequest.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	registerResponse := httptest.NewRecorder()
	app.ServeHTTP(registerResponse, registerRequest)
	if registerResponse.Code != http.StatusSeeOther || registerResponse.Header().Get("Location") != "/account-pending" {
		t.Fatalf("register status/location = %d/%q, want pending redirect", registerResponse.Code, registerResponse.Header().Get("Location"))
	}
	if len(registerResponse.Result().Cookies()) != 0 {
		t.Fatal("registration created an authenticated session before approval")
	}

	loginForm := url.Values{"email": {"pending@example.com"}, "password": {"password123"}}
	loginRequest := httptest.NewRequest(http.MethodPost, "/login", strings.NewReader(loginForm.Encode()))
	loginRequest.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	loginResponse := httptest.NewRecorder()
	app.ServeHTTP(loginResponse, loginRequest)
	if loginResponse.Code != http.StatusOK || len(loginResponse.Result().Cookies()) != 0 ||
		!strings.Contains(loginResponse.Body.String(), "masih menunggu persetujuan") {
		t.Fatalf("pending login response = %d, want blocked page without session", loginResponse.Code)
	}
	adminRequest := httptest.NewRequest(http.MethodGet, "/admin", nil)
	adminRequest.AddCookie(&http.Cookie{Name: sessionCookieName, Value: "admin-approval-session"})
	adminResponse := httptest.NewRecorder()
	app.ServeHTTP(adminResponse, adminRequest)
	if adminResponse.Code != http.StatusOK || !strings.Contains(adminResponse.Body.String(), "Butuh Approval") ||
		!strings.Contains(adminResponse.Body.String(), "pending@example.com") || !strings.Contains(adminResponse.Body.String(), "Manajemen Pengguna") {
		t.Fatalf("admin dashboard did not render approval queue: status %d", adminResponse.Code)
	}

	approvalForm := url.Values{"uid": {"pending-user"}, "decision": {"approved"}}
	approvalRequest := httptest.NewRequest(http.MethodPost, "/admin/approval", strings.NewReader(approvalForm.Encode()))
	approvalRequest.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	approvalRequest.AddCookie(&http.Cookie{Name: sessionCookieName, Value: "admin-approval-session"})
	approvalResponse := httptest.NewRecorder()
	app.ServeHTTP(approvalResponse, approvalRequest)
	if approvalResponse.Code != http.StatusSeeOther || approvalResponse.Header().Get("Location") != "/admin?approval=approved" {
		t.Fatalf("approval response = %d %q", approvalResponse.Code, approvalResponse.Header().Get("Location"))
	}
	profile, found, err := app.userFirebase.getUserProfile(context.Background(), "pending-user")
	if err != nil || !found || profile.ApprovalStatus != "approved" {
		t.Fatalf("approved profile = %+v, found %t, error %v", profile, found, err)
	}

	loginRequest = httptest.NewRequest(http.MethodPost, "/login", strings.NewReader(loginForm.Encode()))
	loginRequest.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	loginResponse = httptest.NewRecorder()
	app.ServeHTTP(loginResponse, loginRequest)
	if loginResponse.Code != http.StatusSeeOther || len(loginResponse.Result().Cookies()) == 0 {
		t.Fatalf("approved login response = %d, want session redirect", loginResponse.Code)
	}
}

func TestFirebaseAccountWithoutProfileCannotBypassApproval(t *testing.T) {
	app := newTestApp(t)
	app.superAdminEmail = "admin@example.com"
	authServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"localId":"profileless-user","idToken":"user-token","refreshToken":"refresh","expiresIn":"3600","email":"profileless@example.com"}`))
	}))
	defer authServer.Close()
	app.firebase = &firebaseRTDB{authBaseURL: authServer.URL, apiKey: "test-key", httpClient: authServer.Client()}
	form := url.Values{"email": {"profileless@example.com"}, "password": {"password123"}}
	request := httptest.NewRequest(http.MethodPost, "/login", strings.NewReader(form.Encode()))
	request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	response := httptest.NewRecorder()
	app.ServeHTTP(response, request)
	if response.Code != http.StatusOK || len(response.Result().Cookies()) != 0 ||
		!strings.Contains(response.Body.String(), "masih menunggu persetujuan") {
		t.Fatalf("profileless Firebase login response = %d, want pending and no session", response.Code)
	}
	profile, found, err := app.userFirebase.getUserProfile(context.Background(), "profileless-user")
	if err != nil || !found || profile.ApprovalStatus != "pending" {
		t.Fatalf("provisioned Firebase profile = %+v, found = %t, error = %v", profile, found, err)
	}
}

func TestPasswordResetEmailCodeUpdatesFirebasePassword(t *testing.T) {
	app := newTestApp(t)
	seedTestUser(t, app, "admin-reset-session")
	targetProfile := firebaseUserProfile{
		UID:            "reset-user-uid",
		Name:           "Reset User",
		Email:          "reset@example.com",
		Phone:          "08123456789",
		Role:           "user",
		ApprovalStatus: "approved",
		Petaks:         map[string]firebaseUserPlot{},
	}
	if err := app.userFirebase.putUserProfile(context.Background(), targetProfile); err != nil {
		t.Fatal(err)
	}
	adminClient, getUpdatedPassword, _, closeServer := newTestFirebaseAdmin(t)
	defer closeServer()
	app.firebaseAdmin = adminClient
	sentCode := ""
	app.otpEmailSender = func(_ context.Context, recipient, code string) error {
		if recipient != targetProfile.Email {
			t.Errorf("reset email recipient = %q, want %q", recipient, targetProfile.Email)
		}
		sentCode = code
		return nil
	}

	resetRequest := httptest.NewRequest(http.MethodPost, "/forgot-password",
		strings.NewReader(url.Values{"email": {targetProfile.Email}}.Encode()))
	resetRequest.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resetResponse := httptest.NewRecorder()
	app.ServeHTTP(resetResponse, resetRequest)
	if resetResponse.Code != http.StatusOK || len(sentCode) != 6 || !allDigits(sentCode) ||
		strings.Count(resetResponse.Body.String(), `class="otp-digit"`) != 6 {
		t.Fatalf("request reset response=%d and email code=%q", resetResponse.Code, sentCode)
	}
	if strings.Contains(resetResponse.Body.String(), sentCode) {
		t.Fatal("reset code was included in the rendered response")
	}

	verifyForm := url.Values{
		"email":                 {targetProfile.Email},
		"code":                  {sentCode},
		"password":              {"new-password-123"},
		"password_confirmation": {"new-password-123"},
	}
	verifyRequest := httptest.NewRequest(http.MethodPost, "/password-reset", strings.NewReader(verifyForm.Encode()))
	verifyRequest.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	verifyResponse := httptest.NewRecorder()
	app.ServeHTTP(verifyResponse, verifyRequest)
	if verifyResponse.Code != http.StatusSeeOther || verifyResponse.Header().Get("Location") != "/login?updated=true" {
		t.Fatalf("password reset response = %d %q", verifyResponse.Code, verifyResponse.Header().Get("Location"))
	}
	if got := getUpdatedPassword(); got != "new-password-123" {
		t.Fatalf("Firebase updated password = %q", got)
	}
	var codeCount int
	if err := app.db.QueryRow("SELECT COUNT(*) FROM password_reset_codes").Scan(&codeCount); err != nil || codeCount != 0 {
		t.Fatalf("remaining reset codes = %d, error = %v; want consumed", codeCount, err)
	}
}

func TestRejectingAccountDeletesFirebaseAuthAndRecordsDecision(t *testing.T) {
	app := newTestApp(t)
	const adminSession = "admin-rejection-session"
	seedTestUser(t, app, adminSession)
	pending := firebaseUserProfile{
		UID:            "rejected-user-uid",
		Name:           "Akun Ditolak",
		Email:          "rejected@example.com",
		Role:           "user",
		ApprovalStatus: "pending",
		Petaks:         map[string]firebaseUserPlot{},
	}
	if err := app.userFirebase.putUserProfile(context.Background(), pending); err != nil {
		t.Fatal(err)
	}
	adminClient, _, getDeletedUID, closeServer := newTestFirebaseAdmin(t)
	defer closeServer()
	app.firebaseAdmin = adminClient

	form := url.Values{"uid": {pending.UID}, "decision": {"rejected"}}
	request := httptest.NewRequest(http.MethodPost, "/admin/approval", strings.NewReader(form.Encode()))
	request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	request.AddCookie(&http.Cookie{Name: sessionCookieName, Value: adminSession})
	response := httptest.NewRecorder()
	app.ServeHTTP(response, request)
	if response.Code != http.StatusSeeOther || response.Header().Get("Location") != "/admin?approval=rejected" {
		t.Fatalf("rejection response = %d %q", response.Code, response.Header().Get("Location"))
	}
	if got := getDeletedUID(); got != pending.UID {
		t.Fatalf("Firebase deleted UID = %q, want %q", got, pending.UID)
	}
	profile, found, err := app.userFirebase.getUserProfile(context.Background(), pending.UID)
	if err != nil || !found || profile.ApprovalStatus != "rejected" {
		t.Fatalf("rejected profile = %+v, found = %t, error = %v", profile, found, err)
	}
	history, err := app.userFirebase.getApprovalHistory(context.Background(), 50)
	if err != nil || len(history) != 1 || history[0].UID != pending.UID || history[0].Status != "rejected" {
		t.Fatalf("approval history = %+v, error = %v", history, err)
	}
}

func TestProfileEditUpdatesFirebaseAndLocalMirror(t *testing.T) {
	app := newTestApp(t)
	const token = "profile-edit-session"
	seedTestUser(t, app, token)
	form := url.Values{"name": {"Petani Diperbarui"}, "phone": {"+62 812 3456 7890"}}
	request := httptest.NewRequest(http.MethodPost, "/profile/edit", strings.NewReader(form.Encode()))
	request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	request.AddCookie(&http.Cookie{Name: sessionCookieName, Value: token})
	response := httptest.NewRecorder()
	app.ServeHTTP(response, request)
	if response.Code != http.StatusSeeOther || response.Header().Get("Location") != "/profile/edit?updated=true" {
		t.Fatalf("profile update response = %d %q", response.Code, response.Header().Get("Location"))
	}
	profile, found, err := app.userFirebase.getUserProfile(context.Background(), "test-firebase-uid")
	if err != nil || !found || profile.Name != "Petani Diperbarui" || profile.Phone != "+62 812 3456 7890" {
		t.Fatalf("updated Firebase profile = %+v, found = %t, error = %v", profile, found, err)
	}
	user, err := app.getUser("farmer@example.com")
	if err != nil || user.Name != profile.Name || user.Phone != profile.Phone {
		t.Fatalf("updated local profile = %+v, error = %v", user, err)
	}
}

func TestHistorySearchAndDateFilterUsesRecentFirebaseRecords(t *testing.T) {
	location := time.FixedZone("WITA", 8*60*60)
	selectedTime := time.Date(2026, 12, 3, 10, 0, 0, 0, location)
	otherTime := time.Date(2026, 12, 2, 10, 0, 0, 0, location)
	on, off := true, false
	records := map[string]deviceEvent{
		"event-today":     {TimestampMS: selectedTime.UnixMilli(), PumpOn: &on, Mode: "Manual"},
		"event-yesterday": {TimestampMS: otherTime.UnixMilli(), PumpOn: &off, Mode: "Otomatis"},
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/riwayat.json") {
			if r.URL.Query().Get("limitToLast") != strconv.Itoa(firebaseChartHistoryLimit) {
				t.Errorf("history filter limit = %q", r.URL.Query().Get("limitToLast"))
			}
			_ = json.NewEncoder(w).Encode(records)
			return
		}
		writeFirebaseDeviceBranch(w, r)
	}))
	defer server.Close()

	app := newTestApp(t)
	const token = "history-filter-session"
	seedTestUser(t, app, token)
	setTestPlotDevice(t, app, "Petak A", "farm-1")
	app.firebase = &firebaseRTDB{
		databaseURL: server.URL,
		authToken:   "test-id-token",
		devicesPath: "devices",
		httpClient:  server.Client(),
	}
	request := httptest.NewRequest(http.MethodGet,
		"/history?petak=Petak+A&q=pompa+menyala&date=2026-12-03", nil)
	request.AddCookie(&http.Cookie{Name: sessionCookieName, Value: token})
	response := httptest.NewRecorder()
	app.ServeHTTP(response, request)
	body := response.Body.String()
	if response.Code != http.StatusOK || strings.Count(body, "data-event-key=") != 1 ||
		!strings.Contains(body, "event-today") || strings.Contains(body, "event-yesterday") {
		t.Fatalf("filtered history response failed: status %d, body %s", response.Code, body)
	}
	if !strings.Contains(body, `value="pompa menyala"`) || !strings.Contains(body, `value="2026-12-03"`) {
		t.Error("history filters did not preserve the current search and date values")
	}
}

func newTestFirebaseAdmin(t *testing.T) (*firebaseAdmin, func() string, func() string, func()) {
	t.Helper()
	privateKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	var updatedPassword string
	var deletedUID string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/token" {
			_, _ = w.Write([]byte(`{"access_token":"admin-access-token","expires_in":3600}`))
			return
		}
		if r.URL.Path != "/v1/projects/test-project/accounts:update" && r.URL.Path != "/v1/projects/test-project/accounts:delete" {
			http.NotFound(w, r)
			return
		}
		if r.Header.Get("Authorization") != "Bearer admin-access-token" {
			http.Error(w, "missing bearer token", http.StatusUnauthorized)
			return
		}
		var payload struct {
			LocalID  string `json:"localId"`
			Password string `json:"password"`
		}
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			http.Error(w, "invalid body", http.StatusBadRequest)
			return
		}
		if strings.HasSuffix(r.URL.Path, "accounts:update") {
			if payload.LocalID != "reset-user-uid" {
				http.Error(w, "wrong local id", http.StatusBadRequest)
				return
			}
			updatedPassword = payload.Password
		} else {
			if payload.LocalID != "rejected-user-uid" {
				http.Error(w, "wrong local id", http.StatusBadRequest)
				return
			}
			deletedUID = payload.LocalID
		}
		_, _ = w.Write([]byte(`{}`))
	}))
	admin := &firebaseAdmin{
		credentials: firebaseAdminCredentials{ProjectID: "test-project", ClientEmail: "admin@example.com"},
		privateKey:  privateKey,
		httpClient:  server.Client(),
		tokenURL:    server.URL + "/token",
		identityURL: server.URL,
	}
	return admin, func() string { return updatedPassword }, func() string { return deletedUID }, server.Close
}
func TestRegisterAndAddPetakPersistInFirebaseAcrossRestart(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "icare.sqlite")
	app := newTestAppAtPath(t, dbPath)
	authServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"localId":"firebase-farmer","idToken":"test-id-token","refreshToken":"test-refresh","expiresIn":"3600","email":"farmer@example.com"}`))
	}))
	defer authServer.Close()
	app.firebase = &firebaseRTDB{
		databaseURL: "https://firebase.test",
		authBaseURL: authServer.URL,
		apiKey:      "test-api-key",
		httpClient:  authServer.Client(),
		devicesPath: "devices",
	}
	app.superAdminEmail = "admin@example.com"

	registerForm := url.Values{
		"name":                  {"Petani"},
		"email":                 {"farmer@example.com"},
		"phone":                 {"08123456789"},
		"password":              {"password123"},
		"password_confirmation": {"password123"},
		"terms":                 {"on"},
	}
	registerRequest := httptest.NewRequest(http.MethodPost, "/register", strings.NewReader(registerForm.Encode()))
	registerRequest.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	registerResponse := httptest.NewRecorder()
	app.ServeHTTP(registerResponse, registerRequest)
	if registerResponse.Code != http.StatusSeeOther {
		t.Fatalf("POST /register status = %d, want %d: %s", registerResponse.Code, http.StatusSeeOther, registerResponse.Body.String())
	}
	profile, found, err := app.userFirebase.getUserProfile(context.Background(), "firebase-farmer")
	if err != nil {
		t.Fatal(err)
	}
	if !found || profile.Name != "Petani" || profile.Email != "farmer@example.com" || profile.Phone != "08123456789" ||
		profile.Role != "user" || profile.ApprovalStatus != "pending" || profile.CreatedAtMS <= 0 {
		t.Fatalf("registered Firebase profile = %+v, found = %t", profile, found)
	}
	if len(registerResponse.Result().Cookies()) != 0 || registerResponse.Header().Get("Location") != "/account-pending" {
		t.Fatal("new registration must wait for administrator approval without starting a session")
	}
	profile.ApprovalStatus = "approved"
	if err := app.userFirebase.putUserProfile(context.Background(), profile); err != nil {
		t.Fatal(err)
	}
	app.superAdminEmail = "farmer@example.com"
	loginForm := url.Values{"email": {"farmer@example.com"}, "password": {"password123"}}
	loginRequest := httptest.NewRequest(http.MethodPost, "/login", strings.NewReader(loginForm.Encode()))
	loginRequest.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	loginResponse := httptest.NewRecorder()
	app.ServeHTTP(loginResponse, loginRequest)
	if loginResponse.Code != http.StatusSeeOther || len(loginResponse.Result().Cookies()) == 0 {
		t.Fatalf("POST /login after approval status = %d, want authenticated redirect", loginResponse.Code)
	}
	cookie := loginResponse.Result().Cookies()[0]

	plotForm := url.Values{"name": {"Petak B"}, "device_id": {"firebase-device-2"}}
	plotRequest := httptest.NewRequest(http.MethodPost, "/plots", strings.NewReader(plotForm.Encode()))
	plotRequest.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	plotRequest.AddCookie(cookie)
	plotResponse := httptest.NewRecorder()
	app.ServeHTTP(plotResponse, plotRequest)
	if plotResponse.Code != http.StatusSeeOther || plotResponse.Header().Get("Location") != "/?petak=Petak+B" {
		t.Fatalf("POST /plots response = %d, %q; want redirect to new petak", plotResponse.Code, plotResponse.Header().Get("Location"))
	}

	duplicateRequest := httptest.NewRequest(http.MethodPost, "/plots", strings.NewReader(plotForm.Encode()))
	duplicateRequest.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	duplicateRequest.AddCookie(cookie)
	duplicateResponse := httptest.NewRecorder()
	app.ServeHTTP(duplicateResponse, duplicateRequest)
	if duplicateResponse.Code != http.StatusConflict {
		t.Fatalf("duplicate POST /plots status = %d, want %d", duplicateResponse.Code, http.StatusConflict)
	}

	if err := app.db.Close(); err != nil {
		t.Fatal(err)
	}
	restartedApp := newTestAppAtPath(t, dbPath)
	restartedApp.firebase = app.firebase
	restartedApp.userFirebase = app.userFirebase
	restartedApp.superAdminEmail = "farmer@example.com"
	loginRequest = httptest.NewRequest(http.MethodPost, "/login", strings.NewReader(loginForm.Encode()))
	loginRequest.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	loginResponse = httptest.NewRecorder()
	restartedApp.ServeHTTP(loginResponse, loginRequest)
	if loginResponse.Code != http.StatusSeeOther {
		t.Fatalf("POST /login after restart status = %d, want %d", loginResponse.Code, http.StatusSeeOther)
	}

	dashboardRequest := httptest.NewRequest(http.MethodGet, "/?petak=Petak+B", nil)
	dashboardRequest.AddCookie(loginResponse.Result().Cookies()[0])
	dashboardResponse := httptest.NewRecorder()
	restartedApp.ServeHTTP(dashboardResponse, dashboardRequest)
	body := dashboardResponse.Body.String()
	if dashboardResponse.Code != http.StatusOK || !strings.Contains(body, "Petak B") || !strings.Contains(body, "firebase-device-2") {
		t.Fatalf("dashboard after restart did not include saved account plots: status %d", dashboardResponse.Code)
	}
}

func TestRegularUserCannotAddPlot(t *testing.T) {
	app := newTestApp(t)
	const token = "regular-user-session"
	salt := []byte("regular-salt")
	hash := pbkdf2SHA256([]byte("password123"), salt, passwordRounds, 32)
	if _, err := app.db.Exec(
		"INSERT INTO users (email, name, phone, password_salt, password_hash, role, firebase_uid) VALUES (?, ?, ?, ?, ?, ?, ?)",
		"regular@example.com", "Pengguna", "", salt, hash, "user", "regular-firebase-uid",
	); err != nil {
		t.Fatal(err)
	}
	app.mu.Lock()
	app.sessions[token] = Session{Email: "regular@example.com", ExpiresAt: time.Now().Add(time.Hour)}
	app.mu.Unlock()

	form := url.Values{"name": {"Petak B"}, "device_id": {"ESP32_Gateway"}}
	request := httptest.NewRequest(http.MethodPost, "/plots", strings.NewReader(form.Encode()))
	request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	request.AddCookie(&http.Cookie{Name: sessionCookieName, Value: token})
	response := httptest.NewRecorder()
	app.ServeHTTP(response, request)
	if response.Code != http.StatusForbidden {
		t.Fatalf("regular POST /plots status = %d, want %d", response.Code, http.StatusForbidden)
	}

	adminPlotForm := url.Values{
		"user_uid":  {"other-firebase-uid"},
		"name":      {"Petak B"},
		"device_id": {"ESP32_Gateway"},
	}
	adminPlotRequest := httptest.NewRequest(http.MethodPost, "/admin/plots", strings.NewReader(adminPlotForm.Encode()))
	adminPlotRequest.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	adminPlotRequest.AddCookie(&http.Cookie{Name: sessionCookieName, Value: token})
	adminPlotResponse := httptest.NewRecorder()
	app.ServeHTTP(adminPlotResponse, adminPlotRequest)
	if adminPlotResponse.Code != http.StatusForbidden {
		t.Fatalf("regular POST /admin/plots status = %d, want %d", adminPlotResponse.Code, http.StatusForbidden)
	}
}

func TestSuperAdminAddsFirebasePlotToUser(t *testing.T) {
	app := newTestApp(t)
	const token = "admin-add-plot-session"
	seedTestUser(t, app, token)
	target := firebaseUserProfile{
		UID:    "target-firebase-uid",
		Name:   "Pengguna",
		Email:  "target@example.com",
		Role:   "user",
		Petaks: map[string]firebaseUserPlot{},
	}
	if err := app.userFirebase.putUserProfile(context.Background(), target); err != nil {
		t.Fatal(err)
	}
	form := url.Values{
		"user_uid":  {target.UID},
		"name":      {"Petak Utara"},
		"device_id": {"ESP32_Gateway"},
	}
	request := httptest.NewRequest(http.MethodPost, "/admin/plots", strings.NewReader(form.Encode()))
	request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	request.AddCookie(&http.Cookie{Name: sessionCookieName, Value: token})
	response := httptest.NewRecorder()
	app.ServeHTTP(response, request)
	if response.Code != http.StatusSeeOther || response.Header().Get("Location") != "/profile" {
		t.Fatalf("admin POST /admin/plots = %d %q, want redirect to profile", response.Code, response.Header().Get("Location"))
	}
	profile, found, err := app.userFirebase.getUserProfile(context.Background(), target.UID)
	if err != nil {
		t.Fatal(err)
	}
	if !found || profile.Petaks["Petak Utara"].DeviceID != "ESP32_Gateway" {
		t.Fatalf("target Firebase profile petaks = %+v, want Petak Utara linked to gateway", profile.Petaks)
	}
}

func TestSuperAdminDashboardShowsPlotsAssignedToUsers(t *testing.T) {
	app := newTestApp(t)
	const token = "admin-view-user-plot-session"
	seedTestUser(t, app, token)
	target := firebaseUserProfile{
		UID:    "target-firebase-uid",
		Name:   "Pengguna",
		Email:  "target@example.com",
		Role:   "user",
		Petaks: map[string]firebaseUserPlot{"Petak Timur": {DeviceID: "target-farm"}},
	}
	if err := app.userFirebase.putUserProfile(context.Background(), target); err != nil {
		t.Fatal(err)
	}
	app.firebase = &firebaseRTDB{}

	request := httptest.NewRequest(http.MethodGet, "/?petak=Petak+Timur&owner_uid=target-firebase-uid", nil)
	request.AddCookie(&http.Cookie{Name: sessionCookieName, Value: token})
	response := httptest.NewRecorder()
	app.ServeHTTP(response, request)
	if response.Code != http.StatusOK {
		t.Fatalf("GET admin dashboard = %d, want %d: %s", response.Code, http.StatusOK, response.Body.String())
	}
	body := response.Body.String()
	for _, expected := range []string{
		"Petak Timur · Pengguna",
		"target-farm",
		`name="owner_uid" value="target-firebase-uid"`,
		"owner_uid=target-firebase-uid",
	} {
		if !strings.Contains(body, expected) {
			t.Errorf("admin dashboard missing %q", expected)
		}
	}
}

func TestRegularUserCannotSelectAnotherUsersPlot(t *testing.T) {
	app := newTestApp(t)
	app.superAdminEmail = "admin@example.com"
	request := httptest.NewRequest(http.MethodPost, "/pump/toggle?petak=Petak+Timur&owner_uid=target-firebase-uid", nil)

	_, _, err := app.selectedDevicePlot(User{
		Email:       "user@example.com",
		FirebaseUID: "user-firebase-uid",
	}, request)
	if err != sql.ErrNoRows {
		t.Fatalf("selectedDevicePlot error = %v, want %v", err, sql.ErrNoRows)
	}
}

func TestRegularUserOnlyGetsStatisticsAndHistoryNavigation(t *testing.T) {
	app := newTestApp(t)
	const token = "regular-user-navigation-session"
	seedTestUser(t, app, token)
	app.superAdminEmail = "admin@example.com"
	app.firebase = &firebaseRTDB{}

	request := httptest.NewRequest(http.MethodGet, "/", nil)
	request.AddCookie(&http.Cookie{Name: sessionCookieName, Value: token})
	response := httptest.NewRecorder()
	app.ServeHTTP(response, request)
	body := response.Body.String()
	if response.Code != http.StatusOK {
		t.Fatalf("GET regular dashboard = %d, want %d", response.Code, http.StatusOK)
	}
	for _, expected := range []string{">Statistik</a>", ">Riwayat</a>", `href="/profile">Profil</a>`} {
		if !strings.Contains(body, expected) {
			t.Errorf("regular navigation missing %q", expected)
		}
	}
	for _, forbidden := range []string{`href="/devices`} {
		if strings.Contains(body, forbidden) {
			t.Errorf("regular navigation unexpectedly contains %q", forbidden)
		}
	}

	request = httptest.NewRequest(http.MethodGet, "/profile", nil)
	request.AddCookie(&http.Cookie{Name: sessionCookieName, Value: token})
	response = httptest.NewRecorder()
	app.ServeHTTP(response, request)
	if response.Code != http.StatusOK || !strings.Contains(response.Body.String(), "Foto profil") {
		t.Fatalf("GET /profile for regular user = %d, want accessible profile page", response.Code)
	}

	request = httptest.NewRequest(http.MethodGet, "/devices", nil)
	request.AddCookie(&http.Cookie{Name: sessionCookieName, Value: token})
	response = httptest.NewRecorder()
	app.ServeHTTP(response, request)
	if response.Code != http.StatusSeeOther || response.Header().Get("Location") != "/" {
		t.Errorf("GET /devices for regular user = %d %q, want redirect to dashboard", response.Code, response.Header().Get("Location"))
	}
}

func TestRegularUserCanUploadAndDeleteProfilePicture(t *testing.T) {
	app := newTestApp(t)
	const token = "profile-picture-user-session"
	seedTestUser(t, app, token)
	app.superAdminEmail = "admin@example.com"

	var picture bytes.Buffer
	if err := png.Encode(&picture, image.NewRGBA(image.Rect(0, 0, 4, 4))); err != nil {
		t.Fatal(err)
	}
	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	part, err := writer.CreateFormFile("picture", "profile.png")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := part.Write(picture.Bytes()); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}

	request := httptest.NewRequest(http.MethodPost, "/profile/picture", &body)
	request.Header.Set("Content-Type", writer.FormDataContentType())
	request.AddCookie(&http.Cookie{Name: sessionCookieName, Value: token})
	response := httptest.NewRecorder()
	app.ServeHTTP(response, request)
	if response.Code != http.StatusSeeOther || response.Header().Get("Location") != "/profile?picture=updated" {
		t.Fatalf("upload response = %d %q, want successful redirect", response.Code, response.Header().Get("Location"))
	}

	request = httptest.NewRequest(http.MethodGet, "/profile/picture", nil)
	request.AddCookie(&http.Cookie{Name: sessionCookieName, Value: token})
	response = httptest.NewRecorder()
	app.ServeHTTP(response, request)
	if response.Code != http.StatusOK || response.Header().Get("Content-Type") != "image/png" ||
		!bytes.Equal(response.Body.Bytes(), picture.Bytes()) {
		t.Fatalf("profile picture response = %d, content type %q, want uploaded PNG", response.Code, response.Header().Get("Content-Type"))
	}

	request = httptest.NewRequest(http.MethodGet, "/profile", nil)
	request.AddCookie(&http.Cookie{Name: sessionCookieName, Value: token})
	response = httptest.NewRecorder()
	app.ServeHTTP(response, request)
	if response.Code != http.StatusOK || !strings.Contains(response.Body.String(), `src="/profile/picture"`) ||
		!strings.Contains(response.Body.String(), `action="/profile/picture/delete"`) {
		t.Fatal("profile page did not show uploaded picture and delete action")
	}

	request = httptest.NewRequest(http.MethodGet, "/", nil)
	request.AddCookie(&http.Cookie{Name: sessionCookieName, Value: token})
	response = httptest.NewRecorder()
	app.ServeHTTP(response, request)
	if response.Code != http.StatusOK || !strings.Contains(response.Body.String(), `alt="Foto profil Petani"`) {
		t.Fatal("dashboard did not display the uploaded profile picture")
	}

	request = httptest.NewRequest(http.MethodPost, "/profile/picture/delete", nil)
	request.AddCookie(&http.Cookie{Name: sessionCookieName, Value: token})
	response = httptest.NewRecorder()
	app.ServeHTTP(response, request)
	if response.Code != http.StatusSeeOther || response.Header().Get("Location") != "/profile?picture=removed" {
		t.Fatalf("delete response = %d %q, want successful redirect", response.Code, response.Header().Get("Location"))
	}

	request = httptest.NewRequest(http.MethodGet, "/profile/picture", nil)
	request.AddCookie(&http.Cookie{Name: sessionCookieName, Value: token})
	response = httptest.NewRecorder()
	app.ServeHTTP(response, request)
	if response.Code != http.StatusNotFound {
		t.Fatalf("deleted profile picture status = %d, want %d", response.Code, http.StatusNotFound)
	}

	request = httptest.NewRequest(http.MethodGet, "/profile/picture", nil)
	response = httptest.NewRecorder()
	app.ServeHTTP(response, request)
	if response.Code != http.StatusSeeOther || response.Header().Get("Location") != "/login" {
		t.Fatalf("unauthenticated profile picture response = %d %q, want login redirect", response.Code, response.Header().Get("Location"))
	}
}

func TestProfilePictureRejectsNonImageFiles(t *testing.T) {
	app := newTestApp(t)
	const token = "profile-picture-invalid-session"
	seedTestUser(t, app, token)
	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	part, err := writer.CreateFormFile("picture", "not-an-image.txt")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := part.Write([]byte("not an image")); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}

	request := httptest.NewRequest(http.MethodPost, "/profile/picture", &body)
	request.Header.Set("Content-Type", writer.FormDataContentType())
	request.AddCookie(&http.Cookie{Name: sessionCookieName, Value: token})
	response := httptest.NewRecorder()
	app.ServeHTTP(response, request)
	if response.Code != http.StatusSeeOther || response.Header().Get("Location") != "/profile?picture=invalid" {
		t.Fatalf("invalid upload response = %d %q, want invalid-image redirect", response.Code, response.Header().Get("Location"))
	}
	var pictureLength int
	if err := app.db.QueryRow("SELECT COALESCE(length(profile_picture), 0) FROM users WHERE email = ?", "farmer@example.com").Scan(&pictureLength); err != nil {
		t.Fatal(err)
	}
	if pictureLength != 0 {
		t.Fatalf("invalid upload stored %d bytes, want no profile picture", pictureLength)
	}
}

func TestAuthenticationPagesArePublic(t *testing.T) {
	app := newTestApp(t)
	for _, path := range []string{"/login", "/register"} {
		response := httptest.NewRecorder()
		app.ServeHTTP(response, httptest.NewRequest(http.MethodGet, path, nil))
		if response.Code != http.StatusOK {
			t.Errorf("GET %s status = %d, want %d", path, response.Code, http.StatusOK)
		}
	}
}

func TestGoogleOAuthRoutesAreDisabledUntilFirebaseIntegration(t *testing.T) {
	app := newTestApp(t)
	for _, route := range []struct {
		method string
		path   string
	}{
		{method: http.MethodPost, path: "/auth/google"},
		{method: http.MethodGet, path: "/auth/google/callback"},
	} {
		response := httptest.NewRecorder()
		app.ServeHTTP(response, httptest.NewRequest(route.method, route.path, nil))
		if response.Code != http.StatusNotFound {
			t.Errorf("%s %s status = %d, want %d", route.method, route.path, response.Code, http.StatusNotFound)
		}
	}
}

func TestPumpControlsRejectUnlinkedPetakInsteadOfUsingLocalSimulation(t *testing.T) {
	app := newTestApp(t)
	const token = "test-session"
	seedTestUser(t, app, token)
	if err := app.userFirebase.putUserProfile(context.Background(), firebaseUserProfile{
		UID:    "test-firebase-uid",
		Name:   "Petani",
		Email:  "farmer@example.com",
		Phone:  "08123456789",
		Role:   "super_admin",
		Petaks: map[string]firebaseUserPlot{"Petak A": {}},
	}); err != nil {
		t.Fatal(err)
	}
	app.mu.Lock()
	initialMode, initialPump, initialEvents := app.state.Mode, app.state.PumpOn, len(app.state.Events)
	app.mu.Unlock()

	modeForm := url.Values{"mode": {"manual"}}
	modeRequest := httptest.NewRequest(http.MethodPost, "/pump/mode", strings.NewReader(modeForm.Encode()))
	modeRequest.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	modeRequest.AddCookie(&http.Cookie{Name: sessionCookieName, Value: token})
	modeResponse := httptest.NewRecorder()
	app.ServeHTTP(modeResponse, modeRequest)
	if modeResponse.Code != http.StatusConflict {
		t.Fatalf("POST /pump/mode status = %d, want %d", modeResponse.Code, http.StatusConflict)
	}

	toggleRequest := httptest.NewRequest(http.MethodPost, "/pump/toggle", nil)
	toggleRequest.AddCookie(&http.Cookie{Name: sessionCookieName, Value: token})
	toggleResponse := httptest.NewRecorder()
	app.ServeHTTP(toggleResponse, toggleRequest)
	if toggleResponse.Code != http.StatusConflict {
		t.Fatalf("POST /pump/toggle status = %d, want %d", toggleResponse.Code, http.StatusConflict)
	}

	autoForm := url.Values{"mode": {"auto"}}
	autoRequest := httptest.NewRequest(http.MethodPost, "/pump/mode", strings.NewReader(autoForm.Encode()))
	autoRequest.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	autoRequest.AddCookie(&http.Cookie{Name: sessionCookieName, Value: token})
	autoResponse := httptest.NewRecorder()
	app.ServeHTTP(autoResponse, autoRequest)
	if autoResponse.Code != http.StatusConflict {
		t.Fatalf("POST /pump/mode (auto) status = %d, want %d", autoResponse.Code, http.StatusConflict)
	}
	app.mu.Lock()
	defer app.mu.Unlock()
	if app.state.Mode != initialMode || app.state.PumpOn != initialPump || len(app.state.Events) != initialEvents {
		t.Error("an unlinked plot changed local pump simulation state")
	}
}
