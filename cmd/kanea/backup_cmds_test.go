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
