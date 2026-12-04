package main

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"
)

const firebaseIdentityToolkitScope = "https://www.googleapis.com/auth/identitytoolkit"

type firebaseAdminCredentials struct {
	ProjectID   string `json:"project_id"`
	ClientEmail string `json:"client_email"`
	PrivateKey  string `json:"private_key"`
}

type firebaseAdmin struct {
	credentials firebaseAdminCredentials
	privateKey  *rsa.PrivateKey
	httpClient  *http.Client
	tokenURL    string
	identityURL string

	mu          sync.Mutex
	tokenValue  string
	tokenExpiry time.Time
}

func newFirebaseAdminFromEnv() (*firebaseAdmin, error) {
	path := strings.TrimSpace(os.Getenv("ICARE_FIREBASE_ADMIN_CREDENTIALS_FILE"))
	if path == "" {
		return nil, nil
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read Firebase Admin credentials file: %w", err)
	}
	var credentials firebaseAdminCredentials
	if err := json.Unmarshal(data, &credentials); err != nil {
		return nil, fmt.Errorf("decode Firebase Admin credentials file: %w", err)
	}
	block, _ := pem.Decode([]byte(credentials.PrivateKey))
	if block == nil {
		return nil, errors.New("Firebase Admin credentials contain an invalid private key")
	}
	var privateKey *rsa.PrivateKey
	if parsed, err := x509.ParsePKCS8PrivateKey(block.Bytes); err == nil {
		var ok bool
		privateKey, ok = parsed.(*rsa.PrivateKey)
		if !ok {
			return nil, errors.New("Firebase Admin credentials private key is not RSA")
		}
	} else {
		privateKey, err = x509.ParsePKCS1PrivateKey(block.Bytes)
		if err != nil {
			return nil, errors.New("Firebase Admin credentials contain an invalid RSA private key")
		}
	}
	if credentials.ProjectID == "" || credentials.ClientEmail == "" {
		return nil, errors.New("Firebase Admin credentials require project_id and client_email")
	}
	return &firebaseAdmin{
		credentials: credentials,
		privateKey:  privateKey,
		httpClient:  &http.Client{Timeout: 10 * time.Second},
		tokenURL:    "https://oauth2.googleapis.com/token",
		identityURL: "https://identitytoolkit.googleapis.com",
	}, nil
}

func (a *firebaseAdmin) accessToken(ctx context.Context) (string, error) {
	if a == nil || a.privateKey == nil {
		return "", errors.New("Firebase Admin service-account credentials are not configured")
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.tokenValue != "" && time.Now().Add(time.Minute).Before(a.tokenExpiry) {
		return a.tokenValue, nil
	}
	now := time.Now()
	header, _ := json.Marshal(map[string]string{"alg": "RS256", "typ": "JWT"})
	claims, err := json.Marshal(map[string]any{
		"iss":   a.credentials.ClientEmail,
		"scope": firebaseIdentityToolkitScope,
		"aud":   a.tokenURL,
		"iat":   now.Unix(),
		"exp":   now.Add(time.Hour).Unix(),
	})
	if err != nil {
		return "", fmt.Errorf("create Firebase Admin token claims: %w", err)
	}
	unsigned := base64.RawURLEncoding.EncodeToString(header) + "." +
		base64.RawURLEncoding.EncodeToString(claims)
	digest := sha256.Sum256([]byte(unsigned))
	signature, err := rsa.SignPKCS1v15(rand.Reader, a.privateKey, crypto.SHA256, digest[:])
	if err != nil {
		return "", fmt.Errorf("sign Firebase Admin token: %w", err)
	}
	assertion := unsigned + "." + base64.RawURLEncoding.EncodeToString(signature)
	form := url.Values{
		"grant_type": {"urn:ietf:params:oauth:grant-type:jwt-bearer"},
		"assertion":  {assertion},
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, a.tokenURL, strings.NewReader(form.Encode()))
	if err != nil {
		return "", fmt.Errorf("create Firebase Admin token request: %w", err)
	}
	request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	response, err := a.httpClient.Do(request)
	if err != nil {
		return "", errors.New("Firebase Admin token request failed")
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return "", firebaseResponseError("Firebase Admin token", response)
	}
	var result struct {
		AccessToken string `json:"access_token"`
		ExpiresIn   int    `json:"expires_in"`
	}
	if err := json.NewDecoder(io.LimitReader(response.Body, 1<<20)).Decode(&result); err != nil {
		return "", fmt.Errorf("decode Firebase Admin token response: %w", err)
	}
	if result.AccessToken == "" || result.ExpiresIn <= 0 {
		return "", errors.New("Firebase returned an invalid Admin access token")
	}
	a.tokenValue = result.AccessToken
	a.tokenExpiry = now.Add(time.Duration(result.ExpiresIn) * time.Second)
	return a.tokenValue, nil
}

func (a *firebaseAdmin) updatePassword(ctx context.Context, uid, password string) error {
	if !validFirebaseKey(uid) || len(password) < 8 {
		return errors.New("Firebase password update input is invalid")
	}
	return a.accountRequest(ctx, "accounts:update", map[string]string{
		"localId":  uid,
		"password": password,
	})
}

func (a *firebaseAdmin) deleteUser(ctx context.Context, uid string) error {
	if !validFirebaseKey(uid) {
		return errors.New("Firebase user ID is invalid")
	}
	return a.accountRequest(ctx, "accounts:delete", map[string]string{"localId": uid})
}

func (a *firebaseAdmin) accountRequest(ctx context.Context, method string, payload map[string]string) error {
	if a == nil || a.privateKey == nil {
		return errors.New("Firebase Admin service-account credentials are not configured")
	}
	token, err := a.accessToken(ctx)
	if err != nil {
		return err
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("encode Firebase Admin account request: %w", err)
	}
	endpoint := strings.TrimRight(a.identityURL, "/") + "/v1/projects/" +
		url.PathEscape(a.credentials.ProjectID) + "/" + method
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(string(body)))
	if err != nil {
		return fmt.Errorf("create Firebase Admin account request: %w", err)
	}
	request.Header.Set("Authorization", "Bearer "+token)
	request.Header.Set("Content-Type", "application/json")
	response, err := a.httpClient.Do(request)
	if err != nil {
		return errors.New("Firebase Admin account request failed")
	}
	defer response.Body.Close()
	if response.StatusCode < http.StatusOK || response.StatusCode >= http.StatusMultipleChoices {
		return firebaseResponseError("Firebase Admin "+method, response)
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(response.Body, 4096))
	return nil
}
