package main

import (
	"bufio"
	"crypto/sha256"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"stackbridge/internal/state"
)

func TestDashboardFirstActivitySnapshot(t *testing.T) {
	const password = "test-dashboard-password"
	d := dashboard{credentials: dashboardCredentials{user: "alex", password: sha256.Sum256([]byte(password))}}
	d.app.Config.Helper.State = t.TempDir()
	log := state.Audit(d.app.Config.Helper.State)
	if err := log.Log("request", "example", map[string]any{"id": "request-check", "action": "check"}); err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(d.routes())
	defer server.Close()
	client := server.Client()
	client.Timeout = 5 * time.Second
	for _, project := range []string{"example", "empty"} {
		r, err := http.NewRequestWithContext(t.Context(), http.MethodGet, server.URL+"/api/events?project="+project, nil)
		if err != nil {
			t.Fatal(err)
		}
		r.SetBasicAuth("alex", password)
		response, err := client.Do(r)
		if err != nil {
			t.Fatal(err)
		}
		scanner := bufio.NewScanner(response.Body)
		gotEvent := scanner.Scan() && scanner.Text() == "event: activity" && scanner.Scan()
		data, found := strings.CutPrefix(scanner.Text(), "data: ")
		response.Body.Close()
		var snapshot string
		if !gotEvent || !found || json.Unmarshal([]byte(data), &snapshot) != nil ||
			project == "example" && !strings.Contains(snapshot, "example · check") ||
			project == "empty" && snapshot != "" {
			t.Fatalf("first activity snapshot for %s: %q", project, data)
		}
	}
}

func TestDashboardReviewAccess(t *testing.T) {
	const password = "test-dashboard-password"
	d := dashboard{credentials: dashboardCredentials{user: "alex", password: sha256.Sum256([]byte(password))}}
	handler := d.routes()
	for _, tt := range []struct {
		name, method, path, password string
		reviewHeader                 bool
		want                         int
	}{
		{"private page", "GET", "/", "", false, http.StatusUnauthorized},
		{"private logs", "GET", "/api/events", "wrong", false, http.StatusUnauthorized},
		{"signed in", "GET", "/", password, false, http.StatusOK},
		{"write requires login", "POST", "/api/reviews/invalid", "", true, http.StatusUnauthorized},
		{"write requires custom header", "POST", "/api/reviews/invalid", password, false, http.StatusForbidden},
		{"invalid ID cannot reach state", "POST", "/api/reviews/invalid", password, true, http.StatusNotFound},
	} {
		t.Run(tt.name, func(t *testing.T) {
			r := httptest.NewRequest(tt.method, tt.path, strings.NewReader(`{"Choice":"deny"}`))
			if tt.password != "" {
				r.SetBasicAuth("alex", tt.password)
			}
			r.Header.Set("Content-Type", "application/json")
			if tt.reviewHeader {
				r.Header.Set("X-StackBridge-Review", "1")
			}
			w := httptest.NewRecorder()
			handler.ServeHTTP(w, r)
			if w.Code != tt.want {
				t.Fatalf("got %d, want %d", w.Code, tt.want)
			}
		})
	}
}

func TestDashboardCredentials(t *testing.T) {
	t.Setenv("STACKBRIDGE_WEB_USER", "env-user")
	t.Setenv("STACKBRIDGE_WEB_PASSWORD", "env-password")
	path := filepath.Join(t.TempDir(), "password")
	if err := os.WriteFile(path, []byte("file-password\n"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, tt := range []struct {
		name, user, password, file, wantUser, wantPassword string
	}{
		{"environment", "", "", "", "env-user", "env-password"},
		{"flags take precedence", "cli-user", "12345678", "", "cli-user", "12345678"},
		{"file takes precedence", "", "", path, "env-user", "file-password"},
		{"24 characters", "", strings.Repeat("ü", 24), "", "env-user", strings.Repeat("ü", 24)},
		{"7 characters", "", "1234567", "", "", ""},
		{"25 characters", "", strings.Repeat("a", 25), "", "", ""},
		{"conflicting flags", "", "cli-password", path, "", ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got, err := loadDashboardCredentials(tt.user, tt.password, tt.file)
			if tt.wantPassword == "" {
				if err == nil {
					t.Fatal("expected invalid credentials to be rejected")
				}
				return
			}
			if err != nil || got.user != tt.wantUser || got.password != sha256.Sum256([]byte(tt.wantPassword)) {
				t.Fatalf("unexpected credentials: user %q, error %v", got.user, err)
			}
		})
	}
}

func TestDashboardRequiresBothCredentials(t *testing.T) {
	t.Setenv("STACKBRIDGE_WEB_USER", "")
	t.Setenv("STACKBRIDGE_WEB_PASSWORD", "")
	for _, tt := range []struct {
		name, user, password string
	}{
		{"neither credential", "", ""},
		{"missing password", "cli-user", ""},
		{"missing username", "", "cli-password"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			_, err := loadDashboardCredentials(tt.user, tt.password, "")
			if err == nil || !strings.Contains(err.Error(), "--web-user or STACKBRIDGE_WEB_USER") ||
				!strings.Contains(err.Error(), "--web-password, --web-password-file, or STACKBRIDGE_WEB_PASSWORD") {
				t.Fatalf("expected error listing both credential requirements, got %v", err)
			}
		})
	}
}

func TestDashboardPort(t *testing.T) {
	for _, tt := range []struct {
		name, flag, env string
		want            int
	}{
		{"default", "", "", 8787},
		{"environment", "", "9000", 9000},
		{"flag overrides environment", "9001", "invalid", 9001},
		{"maximum", "65535", "", 65535},
		{"non-numeric", "", "invalid", 0},
		{"zero", "0", "9000", 0},
		{"out of range", "65536", "", 0},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("STACKBRIDGE_WEB_PORT", tt.env)
			got, err := loadDashboardPort(tt.flag)
			if got != tt.want || (err != nil) != (tt.want == 0) {
				t.Fatalf("got port %d, error %v; want port %d", got, err, tt.want)
			}
		})
	}
}
