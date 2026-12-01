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
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func testKeyJSON(t *testing.T, tokenURI string) (*rsa.PrivateKey, []byte) {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	file, err := json.Marshal(map[string]string{
		"type":         "service_account",
		"client_email": "reader@example.iam.gserviceaccount.com",
		"private_key":  string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der})),
		"token_uri":    tokenURI,
	})
	if err != nil {
		t.Fatal(err)
	}
	return key, file
}

func TestTurnEnvCarriesReadOnlyTokenSignedByServiceAccount(t *testing.T) {
	var key *rsa.PrivateKey
	var claims struct {
		Iss, Scope, Aud string
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseForm(); err != nil || r.Form.Get("grant_type") != "urn:ietf:params:oauth:grant-type:jwt-bearer" {
			http.Error(w, "bad grant", http.StatusBadRequest)
			return
		}
		parts := strings.Split(r.Form.Get("assertion"), ".")
		if len(parts) != 3 {
			http.Error(w, "bad assertion", http.StatusBadRequest)
			return
		}
		signature, _ := base64.RawURLEncoding.DecodeString(parts[2])
		digest := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
		if rsa.VerifyPKCS1v15(&key.PublicKey, crypto.SHA256, digest[:], signature) != nil {
			http.Error(w, "bad signature", http.StatusUnauthorized)
			return
		}
		payload, _ := base64.RawURLEncoding.DecodeString(parts[1])
		_ = json.Unmarshal(payload, &claims)
		_, _ = w.Write([]byte(`{"access_token":"ya29.turn","expires_in":3599,"token_type":"Bearer"}`))
	}))
	defer server.Close()
	key, keyJSON := testKeyJSON(t, server.URL)
	account, err := NewServiceAccount(keyJSON)
	if err != nil {
		t.Fatal(err)
	}

	env, cleanup, err := account.TurnEnv(context.Background())
	if err != nil {
		t.Fatalf("TurnEnv() error = %v", err)
	}
	cleanup()

	if len(env) != 1 || env[0] != TokenEnv+"=ya29.turn" {
		t.Fatalf("TurnEnv() = %q, want the minted token in %s", env, TokenEnv)
	}
	if claims.Iss != "reader@example.iam.gserviceaccount.com" || claims.Scope != readOnlyScope || claims.Aud != server.URL {
		t.Fatalf("assertion claims = %+v, want the service account asking the token endpoint for read-only Drive", claims)
	}
}

func TestNewServiceAccountRejectsOtherKeyFiles(t *testing.T) {
	if _, err := NewServiceAccount([]byte(`{"type":"authorized_user","client_id":"x"}`)); err == nil {
		t.Fatal("NewServiceAccount() accepted a user credential, want an error")
	}
}
