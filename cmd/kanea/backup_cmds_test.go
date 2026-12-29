package main

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/m18h/kanea/internal/api"
)

// A node with no destination answers every backup route with a 503 whose body
// is a correlation id. The commands must say what is wrong, not relay the id.
func TestBackupCommandsNameAMissingDestination(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
		if err := json.NewEncoder(w).Encode(api.Error{Error: "internal error (ref 31addf139553)"}); err != nil {
			t.Error(err)
		}
	}))
	defer srv.Close()
	remote := []string{"--url", srv.URL, "--token", "t"}

	cases := []struct {
		name string
		run  func() error
	}{
		{"list", func() error { return runBackup(append([]string{"list"}, remote...)) }},
		{"create", func() error { return runBackup(append([]string{"create"}, remote...)) }},
		{"verify", func() error { return runBackup(append([]string{"verify"}, append(remote, "20261206T112020Z")...)) }},
		{"restore", func() error { return runRestore(append([]string{"--snapshot", "20261206T112020Z"}, remote...)) }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.run()
			if !errors.Is(err, errNoDestination) {
				t.Fatalf("err = %v, want errNoDestination", err)
			}
			if strings.Contains(err.Error(), "internal error") {
				t.Errorf("the correlation id leaked into the message: %v", err)
			}
		})
	}
}

// A node with eighteen projects and no stored project configuration was told
// its archives held "0 projects". The manifest key is unchanged; the noun
// printed for it says what was counted.
func TestRenderCountsNamesProjectConfigurations(t *testing.T) {
	cases := []struct {
		name   string
		counts map[string]int
		want   string
	}{
		{"no counts", nil, "-"},
		{"projects that are only services",
			map[string]int{"services": 61, "allocs": 61, "secrets": 40, "certs": 26, "projects": 0},
			"61 services, 61 allocs, 40 secrets, 26 certs, 0 project configurations"},
		{"an archive written before the key existed",
			map[string]int{"services": 2, "allocs": 2},
			"2 services, 2 allocs"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := renderCounts(tc.counts); got != tc.want {
				t.Errorf("renderCounts = %q, want %q", got, tc.want)
			}
		})
	}
}

// Any other failure stays what the daemon said: a damaged archive must not be
// reported as a missing destination.
func TestBackupErrLeavesOtherFailuresAlone(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusUnprocessableEntity)
		if err := json.NewEncoder(w).Encode(api.Error{Error: "backup: archive is corrupt"}); err != nil {
			t.Error(err)
		}
	}))
	defer srv.Close()

	err := runBackup([]string{"verify", "--url", srv.URL, "--token", "t", "20261206T112020Z"})
	if err == nil || errors.Is(err, errNoDestination) || !strings.Contains(err.Error(), "archive is corrupt") {
		t.Fatalf("err = %v, want the daemon's own message", err)
	}
}
