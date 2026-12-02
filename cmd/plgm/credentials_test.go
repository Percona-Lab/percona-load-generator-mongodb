package main

import (
	"bytes"
	"strings"
	"testing"

	"github.com/Percona-Lab/percona-load-generator-mongodb/internal/config"
)

func TestPromptCredentials(t *testing.T) {
	noPassword := func() ([]byte, error) { t.Fatal("password read"); return nil, nil }

	// No terminal: never reads, connects without credentials.
	cfg := &config.AppConfig{URI: "mongodb://localhost:27017"}
	var out bytes.Buffer
	promptCredentials(cfg, false, strings.NewReader("would-block\n"), &out, noPassword)
	if cfg.ConnectionParams.Username != "" || out.Len() != 0 {
		t.Fatalf("non-interactive run prompted: user %q out %q", cfg.ConnectionParams.Username, out.String())
	}

	// Terminal: asks for the username, then the password.
	cfg = &config.AppConfig{URI: "mongodb://localhost:27017"}
	out.Reset()
	promptCredentials(cfg, true, strings.NewReader("alice\n"), &out, func() ([]byte, error) { return []byte("secret"), nil })
	if cfg.ConnectionParams.Username != "alice" || cfg.ConnectionParams.Password != "secret" || !strings.Contains(out.String(), "Enter Password for user 'alice'") {
		t.Fatalf("interactive: %+v %q", cfg.ConnectionParams, out.String())
	}

	// Terminal, empty answer: no password prompt (unauthenticated server).
	cfg = &config.AppConfig{URI: "mongodb://localhost:27017"}
	out.Reset()
	promptCredentials(cfg, true, strings.NewReader("\n"), &out, noPassword)
	if cfg.ConnectionParams.Username != "" {
		t.Fatalf("empty answer: %+v", cfg.ConnectionParams)
	}

	// Credentials in the URI: nothing to ask.
	cfg = &config.AppConfig{URI: "mongodb://bob:pw@localhost:27017"}
	out.Reset()
	promptCredentials(cfg, true, strings.NewReader(""), &out, noPassword)
	if out.Len() != 0 {
		t.Fatalf("prompted despite URI credentials: %q", out.String())
	}
}
