package config

import (
	"fmt"
	"os"
	"strings"

	"github.com/n-seiji/henge/internal/google"
	"github.com/n-seiji/henge/internal/secretref"
)

type GoogleServiceAccount struct {
	KeyLocation string
	KeyPath     string
}

func loadGoogleServiceAccount() (*GoogleServiceAccount, error) {
	location := strings.TrimSpace(os.Getenv(google.KeyEnv))
	if location == "" {
		return nil, nil
	}
	// Read when the tokens are set up, not here, so a configuration check
	// does not prompt for the Keychain or 1Password.
	if secretref.IsReference(location) {
		if err := secretref.Check(google.KeyEnv, location); err != nil {
			return nil, err
		}
		return &GoogleServiceAccount{KeyLocation: location}, nil
	}
	expanded, err := expandHome(location)
	if err != nil {
		return nil, fmt.Errorf("%s %q: %w", google.KeyEnv, location, err)
	}
	path, err := canonicalPath(expanded)
	if err != nil {
		return nil, fmt.Errorf("%s %q: %w", google.KeyEnv, location, err)
	}
	if _, err := os.Stat(path); err != nil {
		return nil, fmt.Errorf("%s %q: %w", google.KeyEnv, location, err)
	}
	return &GoogleServiceAccount{KeyLocation: path, KeyPath: path}, nil
}
