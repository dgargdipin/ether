package config

import (
	"strings"
	"testing"
)

func TestValidateMetadataBaseURL(t *testing.T) {
	valid := []struct {
		in   string
		want string
	}{
		{"", ""},
		{"   ", ""},
		{"https://api.themoviedb.org/3", "https://api.themoviedb.org/3"},
		{"https://api.themoviedb.org/3/", "https://api.themoviedb.org/3"},
		{"HTTP://tmdb-proxy.metadata.svc.cluster.local:8080/3/", "http://tmdb-proxy.metadata.svc.cluster.local:8080/3"},
		{"http://10.42.0.15:8080/", "http://10.42.0.15:8080"},
		{"http://[::1]:8080/v4/", "http://[::1]:8080/v4"},
		{"  https://proxy.example.com/mdblist  ", "https://proxy.example.com/mdblist"},
	}
	for _, tc := range valid {
		got, err := ValidateMetadataBaseURL(tc.in)
		if err != nil {
			t.Fatalf("ValidateMetadataBaseURL(%q) unexpected error: %v", tc.in, err)
		}
		if got != tc.want {
			t.Fatalf("ValidateMetadataBaseURL(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}

	invalid := []string{
		"ftp://proxy.example.com/3",
		"file:///etc/passwd",
		"javascript:alert(1)",
		"http://user:secret@proxy.example.com/3",
		"https://user@proxy.example.com/3",
		"https://proxy.example.com/3?apikey=abc",
		"https://proxy.example.com/3?",
		"https://proxy.example.com/3#frag",
		"https:///3",
		"http://proxy.example.com:",
		"http://proxy.example.com:0/3",
		"http://proxy.example.com:70000/3",
		"http://proxy.example.com/3 bad",
		"http://proxy.example.com/3\nheader",
		"proxy.example.com/3",
	}
	for _, raw := range invalid {
		got, err := ValidateMetadataBaseURL(raw)
		if err == nil {
			t.Fatalf("ValidateMetadataBaseURL(%q) = %q, want error", raw, got)
		}
		if strings.Contains(err.Error(), "secret") || strings.Contains(err.Error(), "apikey") {
			t.Fatalf("ValidateMetadataBaseURL(%q) leaked input in error: %v", raw, err)
		}
	}
}

func TestEffectiveMetadataBaseURLAndReporting(t *testing.T) {
	t.Setenv(TMDBBaseURLEnv, "")
	t.Setenv(TVDBBaseURLEnv, "")
	t.Setenv(MDBListBaseURLEnv, "")
	t.Setenv(CinemetaURLEnv, "")

	if got := EffectiveMetadataBaseURL(TMDBBaseURLEnv, "https://api.themoviedb.org/3/"); got != "https://api.themoviedb.org/3" {
		t.Fatalf("default = %q", got)
	}
	if got := EnvMetadataEndpoints(); got != nil {
		t.Fatalf("empty endpoints = %v, want nil", got)
	}
	if got := InvalidEnvMetadataEndpoints(); len(got) != 0 {
		t.Fatalf("invalid endpoints = %v, want empty", got)
	}

	t.Setenv(TMDBBaseURLEnv, "http://tmdb-cache.svc.cluster.local:8080/3/")
	t.Setenv(TVDBBaseURLEnv, "ftp://bad.example/v4")
	t.Setenv(MDBListBaseURLEnv, "http://10.0.0.5:8090")
	t.Setenv(CinemetaURLEnv, "https://cinemeta.internal.example/")

	if got := EffectiveMetadataBaseURL(TMDBBaseURLEnv, "https://api.themoviedb.org/3"); got != "http://tmdb-cache.svc.cluster.local:8080/3" {
		t.Fatalf("tmdb override = %q", got)
	}
	if got := EffectiveMetadataBaseURL(TVDBBaseURLEnv, "https://api4.thetvdb.com/v4"); got != "https://api4.thetvdb.com/v4" {
		t.Fatalf("invalid tvdb should fall back to default, got %q", got)
	}

	endpoints := EnvMetadataEndpoints()
	if len(endpoints) != 3 {
		t.Fatalf("endpoints = %v, want 3 entries", endpoints)
	}
	if endpoints["tmdb"].Variable != TMDBBaseURLEnv || endpoints["tmdb"].URL != "http://tmdb-cache.svc.cluster.local:8080/3" {
		t.Fatalf("unexpected tmdb override: %+v", endpoints["tmdb"])
	}
	if endpoints["mdblist"].Variable != MDBListBaseURLEnv || endpoints["mdblist"].URL != "http://10.0.0.5:8090" {
		t.Fatalf("unexpected mdblist override: %+v", endpoints["mdblist"])
	}
	if endpoints["cinemeta"].Variable != CinemetaURLEnv || endpoints["cinemeta"].URL != "https://cinemeta.internal.example" {
		t.Fatalf("unexpected cinemeta override: %+v", endpoints["cinemeta"])
	}

	invalid := InvalidEnvMetadataEndpoints()
	if len(invalid) != 1 || invalid[0].Variable != TVDBBaseURLEnv {
		t.Fatalf("invalid = %+v, want [%s]", invalid, TVDBBaseURLEnv)
	}
}
