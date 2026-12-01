package google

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
	"time"

	"github.com/n-seiji/henge/internal/secretref"
)

// TokenEnv carries the access token to Codex, which sends it to MCP servers
// that name it in bearer_token_env_var. Its name contains TOKEN, so Codex
// keeps it from the commands it runs.
const TokenEnv = "HENGE_GOOGLE_ACCESS_TOKEN"

// Read-only by design: a write scope would let anyone who can mention the
// bot change the shared files.
const readOnlyScope = "https://www.googleapis.com/auth/drive.readonly"

// Only the bot holds the service account's key; work turns get short-lived
// access tokens.
type ServiceAccount struct {
	email    string
	tokenURL string
	key      *rsa.PrivateKey
	http     *http.Client
	now      func() time.Time
}

func NewServiceAccount(keyJSON []byte) (*ServiceAccount, error) {
	var file struct {
		Type        string `json:"type"`
		ClientEmail string `json:"client_email"`
		PrivateKey  string `json:"private_key"`
		TokenURI    string `json:"token_uri"`
	}
	if err := json.Unmarshal(keyJSON, &file); err != nil {
		return nil, fmt.Errorf("parse Google service account key: %w", err)
	}
	if file.Type != "service_account" || file.ClientEmail == "" || file.PrivateKey == "" {
		return nil, errors.New("Google service account key: not a service account JSON key")
	}
	if file.TokenURI == "" {
		file.TokenURI = "https://oauth2.googleapis.com/token"
	}
	key, err := parsePrivateKey(file.PrivateKey)
	if err != nil {
		return nil, err
	}
	return &ServiceAccount{
		email:    file.ClientEmail,
		tokenURL: file.TokenURI,
		key:      key,
		http:     &http.Client{Timeout: 30 * time.Second},
		now:      time.Now,
	}, nil
}

func (s *ServiceAccount) Email() string {
	return s.email
}

func (s *ServiceAccount) Mint(ctx context.Context) (string, error) {
	assertion, err := s.assertion()
	if err != nil {
		return "", err
	}
	form := url.Values{
		"grant_type": {"urn:ietf:params:oauth:grant-type:jwt-bearer"},
		"assertion":  {assertion},
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.tokenURL, strings.NewReader(form.Encode()))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := s.http.Do(req)
	if err != nil {
		return "", fmt.Errorf("mint Google access token: %w", err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return "", fmt.Errorf("mint Google access token: %w", err)
	}
	if resp.StatusCode/100 != 2 {
		return "", fmt.Errorf("mint Google access token: %s: %s", resp.Status, strings.TrimSpace(string(body)))
	}
	var minted struct {
		AccessToken string `json:"access_token"`
	}
	if err := json.Unmarshal(body, &minted); err != nil {
		return "", fmt.Errorf("mint Google access token: %w", err)
	}
	if minted.AccessToken == "" {
		return "", errors.New("mint Google access token: empty token")
	}
	return minted.AccessToken, nil
}

// Not revoked at the end of the turn like GitHub's: the token can only read,
// and it expires an hour after minting.
func (s *ServiceAccount) TurnEnv(ctx context.Context) ([]string, func(), error) {
	token, err := s.Mint(ctx)
	if err != nil {
		return nil, nil, err
	}
	return []string{TokenEnv + "=" + token}, func() {}, nil
}

// iat is backdated to allow for clock drift.
func (s *ServiceAccount) assertion() (string, error) {
	now := s.now()
	header := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"RS256","typ":"JWT"}`))
	claims, err := json.Marshal(map[string]any{
		"iss":   s.email,
		"scope": readOnlyScope,
		"aud":   s.tokenURL,
		"iat":   now.Add(-time.Minute).Unix(),
		"exp":   now.Add(59 * time.Minute).Unix(),
	})
	if err != nil {
		return "", fmt.Errorf("encode Google token request: %w", err)
	}
	signed := header + "." + base64.RawURLEncoding.EncodeToString(claims)
	digest := sha256.Sum256([]byte(signed))
	signature, err := rsa.SignPKCS1v15(rand.Reader, s.key, crypto.SHA256, digest[:])
	if err != nil {
		return "", fmt.Errorf("sign Google token request: %w", err)
	}
	return signed + "." + base64.RawURLEncoding.EncodeToString(signature), nil
}

func parsePrivateKey(keyPEM string) (*rsa.PrivateKey, error) {
	block, _ := pem.Decode([]byte(keyPEM))
	if block == nil {
		return nil, errors.New("Google service account private key is not PEM")
	}
	parsed, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		return nil, fmt.Errorf("parse Google service account private key: %w", err)
	}
	key, ok := parsed.(*rsa.PrivateKey)
	if !ok {
		return nil, errors.New("Google service account private key is not an RSA key")
	}
	return key, nil
}

func LoadKey(ctx context.Context, location string) ([]byte, error) {
	if secretref.IsReference(location) {
		return secretref.ResolveBytes(ctx, KeyEnv, location)
	}
	key, err := os.ReadFile(location)
	if err != nil {
		return nil, fmt.Errorf("read Google service account key: %w", err)
	}
	return key, nil
}

const KeyEnv = "HENGE_GOOGLE_SERVICE_ACCOUNT_KEY"
