package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeTempConfig(t *testing.T, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatalf("failed to write temp config: %v", err)
	}
	return path
}

func TestReadConfigExample(t *testing.T) {
	cfg, err := readConfig("../daily-brief.yaml.example")
	if err != nil {
		t.Fatalf("example config should load and validate: %v", err)
	}
	if len(cfg.Sources.Web) != 4 {
		t.Errorf("expected 4 web sources, got %d", len(cfg.Sources.Web))
	}
	if !cfg.Sources.Email.Enabled || !cfg.Sources.SMA.Enabled || !cfg.Sources.EV.Enabled || !cfg.Sources.TV.Enabled || !cfg.Sources.Pets.Enabled {
		t.Errorf("expected email, SMA, EV, TV and pets to be enabled in the example")
	}
}

func TestReadConfigDefaults(t *testing.T) {
	path := writeTempConfig(t, `
mistral:
  api_key: "key"
telegram:
  token: "tok"
  chat_id: "123"
sources:
  web:
    - name: "Zeit"
      url: "https://www.zeit.de/"
`)
	cfg, err := readConfig(path)
	if err != nil {
		t.Fatalf("readConfig: %v", err)
	}

	checks := map[string]string{
		"model":     cfg.Mistral.Model,
		"base_url":  cfg.Mistral.BaseURL,
		"language":  cfg.Brief.Language,
		"imap_host": cfg.Sources.Email.Host,
	}
	want := map[string]string{
		"model":     "mistral-large-4",
		"base_url":  "https://api.mistral.ai/v1",
		"language":  "en",
		"imap_host": "posteo.de",
	}
	for k, w := range want {
		if checks[k] != w {
			t.Errorf("default %s: got %q, want %q", k, checks[k], w)
		}
	}
	if cfg.Sources.Email.Port != 993 {
		t.Errorf("default imap port: got %d, want 993", cfg.Sources.Email.Port)
	}
	if cfg.Sources.Email.SinceHours != 24 {
		t.Errorf("default since_hours: got %d, want 24", cfg.Sources.Email.SinceHours)
	}
	if cfg.Sources.SMA.Password != "0000" {
		t.Errorf("default SMA password: got %q, want 0000", cfg.Sources.SMA.Password)
	}
	if cfg.Sources.SMA.TimeoutSeconds != 30 {
		t.Errorf("default SMA timeout: got %d, want 30", cfg.Sources.SMA.TimeoutSeconds)
	}
	if cfg.Sources.Weather.URL != "https://api.open-meteo.com/v1/forecast" {
		t.Errorf("default weather url: got %q", cfg.Sources.Weather.URL)
	}
	if cfg.Sources.Weather.Days != 7 {
		t.Errorf("default weather days: got %d, want 7", cfg.Sources.Weather.Days)
	}
	if cfg.Sources.Weather.TimeoutSeconds != 15 {
		t.Errorf("default weather timeout: got %d, want 15", cfg.Sources.Weather.TimeoutSeconds)
	}
	if cfg.Sources.EV.Brand != "Volkswagen" {
		t.Errorf("default EV brand: got %q, want Volkswagen", cfg.Sources.EV.Brand)
	}
	if cfg.Sources.EV.TimeoutSeconds != 30 {
		t.Errorf("default EV timeout: got %d, want 30", cfg.Sources.EV.TimeoutSeconds)
	}
	if cfg.Sources.TV.WindowStart != "21:15" {
		t.Errorf("default TV window_start: got %q, want 21:15", cfg.Sources.TV.WindowStart)
	}
	if cfg.Sources.TV.WindowEnd != "21:30" {
		t.Errorf("default TV window_end: got %q, want 21:30", cfg.Sources.TV.WindowEnd)
	}
	if cfg.Sources.TV.Timezone != "Europe/Berlin" {
		t.Errorf("default TV timezone: got %q, want Europe/Berlin", cfg.Sources.TV.Timezone)
	}
	if cfg.Sources.TV.TimeoutSeconds != 15 {
		t.Errorf("default TV timeout: got %d, want 15", cfg.Sources.TV.TimeoutSeconds)
	}
	if cfg.WebFetch.MaxChars != 8000 {
		t.Errorf("default max_chars: got %d, want 8000", cfg.WebFetch.MaxChars)
	}
}

func TestReadConfigValidation(t *testing.T) {
	cases := []struct {
		name    string
		content string
		wantErr string
	}{
		{
			name: "missing api key",
			content: `
telegram: {token: "t", chat_id: "c"}
sources:
  web: [{name: "Z", url: "https://www.zeit.de/"}]
`,
			wantErr: "api_key",
		},
		{
			name: "missing telegram",
			content: `
mistral: {api_key: "k"}
sources:
  web: [{name: "Z", url: "https://www.zeit.de/"}]
`,
			wantErr: "telegram",
		},
		{
			name: "no sources",
			content: `
mistral: {api_key: "k"}
telegram: {token: "t", chat_id: "c"}
`,
			wantErr: "no sources",
		},
		{
			name: "bad language",
			content: `
mistral: {api_key: "k"}
telegram: {token: "t", chat_id: "c"}
brief: {language: "fr"}
sources:
  web: [{name: "Z", url: "https://www.zeit.de/"}]
`,
			wantErr: "language",
		},
		{
			name: "email without password",
			content: `
mistral: {api_key: "k"}
telegram: {token: "t", chat_id: "c"}
sources:
  email: {enabled: true, username: "you@posteo.de"}
`,
			wantErr: "password",
		},

		{
			name: "ev without password",
			content: `
mistral: {api_key: "k"}
telegram: {token: "t", chat_id: "c"}
sources:
  ev: {enabled: true, user: "you@example.com"}
`,
			wantErr: "password",
		},
		{
			name: "pets without password",
			content: `
mistral: {api_key: "k"}
telegram: {token: "t", chat_id: "c"}
sources:
  pets: {enabled: true, email: "you@example.com"}
`,
			wantErr: "password",
		},
		{
			name: "ev unknown brand",
			content: `
mistral: {api_key: "k"}
telegram: {token: "t", chat_id: "c"}
sources:
  ev: {enabled: true, user: "you@example.com", password: "p", brand: "Tesla"}
`,
			wantErr: "unknown brand",
		},
		{
			name: "weather without coordinates",
			content: `
mistral: {api_key: "k"}
telegram: {token: "t", chat_id: "c"}
sources:
  weather: {enabled: true}
`,
			wantErr: "latitude and longitude",
		},
		{
			name: "weather coordinates out of range",
			content: `
mistral: {api_key: "k"}
telegram: {token: "t", chat_id: "c"}
sources:
  weather: {enabled: true, latitude: 123.0, longitude: 13.4}
`,
			wantErr: "out of range",
		},
		{
			name: "web source without url",
			content: `
mistral: {api_key: "k"}
telegram: {token: "t", chat_id: "c"}
sources:
  web: [{name: "Z"}]
`,
			wantErr: "url",
		},
		{
			name: "tv bad window_start",
			content: `
mistral: {api_key: "k"}
telegram: {token: "t", chat_id: "c"}
sources:
  tv: {enabled: true, window_start: "25:99"}
`,
			wantErr: "window_start",
		},
		{
			name: "tv window start after end",
			content: `
mistral: {api_key: "k"}
telegram: {token: "t", chat_id: "c"}
sources:
  tv: {enabled: true, window_start: "22:00", window_end: "21:00"}
`,
			wantErr: "window_start",
		},
		{
			name: "tv unknown timezone",
			content: `
mistral: {api_key: "k"}
telegram: {token: "t", chat_id: "c"}
sources:
  tv: {enabled: true, timezone: "Mars/Olympus"}
`,
			wantErr: "timezone",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := readConfig(writeTempConfig(t, tc.content))
			if err == nil {
				t.Fatalf("expected error containing %q, got nil", tc.wantErr)
			}
			if !strings.Contains(err.Error(), tc.wantErr) {
				t.Errorf("expected error containing %q, got %q", tc.wantErr, err.Error())
			}
		})
	}
}

func TestReadConfigMissingFile(t *testing.T) {
	if _, err := readConfig(filepath.Join(t.TempDir(), "does-not-exist.yaml")); err == nil {
		t.Fatal("expected error for missing config file")
	}
}

func TestReadConfigRejectsNonPositiveNumerics(t *testing.T) {
	// Negative/zero numeric values must fail validation instead of panicking
	// later (slice bounds) or silently disabling timeouts.
	cases := []struct {
		name    string
		content string
		wantErr string
	}{
		{
			name: "negative max_chars",
			content: `
mistral: {api_key: "k"}
telegram: {token: "t", chat_id: "c"}
web_fetch: {max_chars: -5}
sources:
  web: [{name: "Z", url: "https://www.zeit.de/"}]
`,
			wantErr: "max_chars",
		},
		{
			name: "zero web_fetch timeout",
			content: `
mistral: {api_key: "k"}
telegram: {token: "t", chat_id: "c"}
web_fetch: {timeout_seconds: -1}
sources:
  web: [{name: "Z", url: "https://www.zeit.de/"}]
`,
			wantErr: "timeout_seconds",
		},
		{
			name: "negative since_hours",
			content: `
mistral: {api_key: "k"}
telegram: {token: "t", chat_id: "c"}
sources:
  email: {enabled: true, username: "u", password: "p", since_hours: -24}
`,
			wantErr: "since_hours",
		},
		{
			name: "negative max_messages",
			content: `
mistral: {api_key: "k"}
telegram: {token: "t", chat_id: "c"}
sources:
  email: {enabled: true, username: "u", password: "p", max_messages: -3}
`,
			wantErr: "max_messages",
		},
		{
			name: "bad imap port",
			content: `
mistral: {api_key: "k"}
telegram: {token: "t", chat_id: "c"}
sources:
  email: {enabled: true, username: "u", password: "p", port: 99999}
`,
			wantErr: "port",
		},
		{
			name: "negative weather days",
			content: `
mistral: {api_key: "k"}
telegram: {token: "t", chat_id: "c"}
sources:
  weather: {enabled: true, latitude: 52.5, longitude: 13.4, days: -7}
`,
			wantErr: "days",
		},
		{
			name: "negative tv timeout",
			content: `
mistral: {api_key: "k"}
telegram: {token: "t", chat_id: "c"}
sources:
  tv: {enabled: true, timeout_seconds: -15}
`,
			wantErr: "timeout_seconds",
		},
		{
			name: "temperature out of range",
			content: `
mistral: {api_key: "k", temperature: 5}
telegram: {token: "t", chat_id: "c"}
sources:
  web: [{name: "Z", url: "https://www.zeit.de/"}]
`,
			wantErr: "temperature",
		},
		{
			name: "negative max_iterations",
			content: `
mistral: {api_key: "k", max_iterations: -1}
telegram: {token: "t", chat_id: "c"}
sources:
  web: [{name: "Z", url: "https://www.zeit.de/"}]
`,
			wantErr: "max_iterations",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := readConfig(writeTempConfig(t, tc.content))
			if err == nil {
				t.Fatalf("expected error containing %q, got nil", tc.wantErr)
			}
			if !strings.Contains(err.Error(), tc.wantErr) {
				t.Errorf("expected error containing %q, got %q", tc.wantErr, err.Error())
			}
		})
	}
}

func TestReadConfigStrictRejectsUnknownKeys(t *testing.T) {
	// A typo'd key must fail loudly instead of being silently ignored.
	path := writeTempConfig(t, `
mistral: {api_key: "k", api_keyy_typo: "x"}
telegram: {token: "t", chat_id: "c"}
sources:
  web: [{name: "Z", url: "https://www.zeit.de/"}]
`)
	_, err := readConfig(path)
	if err == nil {
		t.Fatal("expected error for unknown config key")
	}
	if !strings.Contains(err.Error(), "api_keyy_typo") {
		t.Errorf("error should name the unknown key, got %q", err.Error())
	}
}

func TestReadConfigExplicitZeroTemperature(t *testing.T) {
	// temperature: 0 is a valid explicit choice (deterministic), distinct
	// from an unset temperature (default 0.3).
	path := writeTempConfig(t, `
mistral: {api_key: "k", temperature: 0}
telegram: {token: "t", chat_id: "c"}
sources:
  web: [{name: "Z", url: "https://www.zeit.de/"}]
`)
	cfg, err := readConfig(path)
	if err != nil {
		t.Fatalf("temperature: 0 should validate: %v", err)
	}
	if cfg.Mistral.Temperature == nil || *cfg.Mistral.Temperature != 0 {
		t.Errorf("temperature: got %v, want explicit 0", cfg.Mistral.Temperature)
	}
}

func TestReadConfigTVOnlySource(t *testing.T) {
	// sources.tv needs no credentials — it can be the only source.
	path := writeTempConfig(t, `
mistral: {api_key: "k"}
telegram: {token: "t", chat_id: "c"}
sources:
  tv: {enabled: true}
`)
	if _, err := readConfig(path); err != nil {
		t.Fatalf("tv as the only source should validate: %v", err)
	}
}

func TestReadConfigPetsOnlySource(t *testing.T) {
	// sources.pets with credentials can be the only source.
	path := writeTempConfig(t, `
mistral: {api_key: "k"}
telegram: {token: "t", chat_id: "c"}
sources:
  pets: {enabled: true, email: "you@example.com", password: "p"}
`)
	if _, err := readConfig(path); err != nil {
		t.Fatalf("pets as the only source should validate: %v", err)
	}
}

func TestReadConfigZeroCoordinates(t *testing.T) {
	// (0,0) is a valid coordinate (Gulf of Guinea) and must not be rejected
	// as "unset" — latitude/longitude are pointers for exactly this reason.
	path := writeTempConfig(t, `
mistral: {api_key: "k"}
telegram: {token: "t", chat_id: "c"}
sources:
  weather: {enabled: true, latitude: 0.0, longitude: 0.0}
`)
	cfg, err := readConfig(path)
	if err != nil {
		t.Fatalf("(0,0) coordinates should validate: %v", err)
	}
	if cfg.Sources.Weather.Latitude == nil || *cfg.Sources.Weather.Latitude != 0 {
		t.Errorf("latitude: got %v, want explicit 0", cfg.Sources.Weather.Latitude)
	}
	if cfg.Sources.Weather.Longitude == nil || *cfg.Sources.Weather.Longitude != 0 {
		t.Errorf("longitude: got %v, want explicit 0", cfg.Sources.Weather.Longitude)
	}
}

func TestReadConfigPetsTimezone(t *testing.T) {
	// Unset timezone defaults to Europe/Berlin (same as the TV source).
	path := writeTempConfig(t, `
mistral: {api_key: "k"}
telegram: {token: "t", chat_id: "c"}
sources:
  pets: {enabled: true, email: "you@example.com", password: "p"}
`)
	cfg, err := readConfig(path)
	if err != nil {
		t.Fatalf("readConfig: %v", err)
	}
	if cfg.Sources.Pets.Timezone != "Europe/Berlin" {
		t.Errorf("default pets timezone: got %q, want Europe/Berlin", cfg.Sources.Pets.Timezone)
	}

	// An unknown timezone is rejected at config load.
	path2 := writeTempConfig(t, `
mistral: {api_key: "k"}
telegram: {token: "t", chat_id: "c"}
sources:
  pets: {enabled: true, email: "you@example.com", password: "p", timezone: "Mars/Olympus"}
`)
	if _, err := readConfig(path2); err == nil || !strings.Contains(err.Error(), "timezone") {
		t.Errorf("expected an unknown-timezone error, got %v", err)
	}
}
