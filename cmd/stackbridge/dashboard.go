package main

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"stackbridge/internal/config"
	"stackbridge/internal/helper"
	"stackbridge/internal/protocol"
)

//go:embed dashboard/*
var dashboardAssets embed.FS

type dashboardActivity struct {
	mu   sync.Mutex
	text string
}

func (a *dashboardActivity) Write(data []byte) (int, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	const limit = 64 << 10
	a.text += string(data)
	if len(a.text) > limit {
		_, a.text, _ = strings.Cut(a.text[len(a.text)-limit:], "\n")
	}
	return len(data), nil
}

func (a *dashboardActivity) snapshot() string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.text
}

type dashboardCredentials struct {
	user     string
	password [sha256.Size]byte
}

func loadDashboardCredentials(user, password, passwordFile string) (dashboardCredentials, error) {
	if passwordFile != "" && password != "" {
		return dashboardCredentials{}, errors.New("use either --web-password or --web-password-file")
	}
	if user == "" {
		user = os.Getenv("STACKBRIDGE_WEB_USER")
	}
	if passwordFile != "" {
		var err error
		password, err = readDashboardPassword(passwordFile)
		if err != nil {
			return dashboardCredentials{}, err
		}
	} else if password == "" {
		password = os.Getenv("STACKBRIDGE_WEB_PASSWORD")
	}
	if user == "" || password == "" {
		return dashboardCredentials{}, errors.New("--web requires a username (--web-user or STACKBRIDGE_WEB_USER) and a password (--web-password, --web-password-file, or STACKBRIDGE_WEB_PASSWORD)")
	}
	if !utf8.ValidString(user) || strings.ContainsRune(user, ':') || strings.ContainsFunc(user, unicode.IsControl) {
		return dashboardCredentials{}, errors.New("dashboard username cannot contain colons, control characters, or invalid UTF-8")
	}
	size := utf8.RuneCountInString(password)
	if !utf8.ValidString(password) || size < 8 || size > 24 || strings.ContainsFunc(password, unicode.IsControl) {
		return dashboardCredentials{}, errors.New("dashboard password must be 8–24 characters without control characters")
	}
	return dashboardCredentials{user: user, password: sha256.Sum256([]byte(password))}, nil
}

func readDashboardPassword(passwordFile string) (string, error) {
	if err := config.Secure(passwordFile, false); err != nil {
		return "", err
	}
	file, err := os.Open(passwordFile)
	if err != nil {
		return "", err
	}
	defer file.Close()
	// A 24-character UTF-8 password takes at most 96 bytes, plus CRLF.
	password, err := io.ReadAll(io.LimitReader(file, 99))
	if err != nil {
		return "", err
	}
	secret, newline := strings.CutSuffix(string(password), "\n")
	if newline {
		secret = strings.TrimSuffix(secret, "\r")
	}
	return secret, nil
}

func loadDashboardPort(port string) (int, error) {
	if port == "" {
		port = os.Getenv("STACKBRIDGE_WEB_PORT")
	}
	if port == "" {
		return 8787, nil
	}
	number, err := strconv.Atoi(port)
	if err != nil || number < 1 || number > 65535 {
		return 0, errors.New("--web-port or STACKBRIDGE_WEB_PORT must be a port number from 1 to 65535")
	}
	return number, nil
}

func startDashboard(parent context.Context, app helper.App, credentials dashboardCredentials, port int) (func(), error) {
	address := net.JoinHostPort("127.0.0.1", strconv.Itoa(port))
	listener, err := net.Listen("tcp4", address)
	if err != nil {
		return nil, fmt.Errorf("start StackBridge dashboard on %s: %w", address, err)
	}
	ctx, cancel := context.WithCancel(parent)
	d := dashboard{app: app, credentials: credentials, activityReady: make(chan struct{})}
	server := &http.Server{
		Handler:           d.routes(),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       10 * time.Second,
		WriteTimeout:      15 * time.Second,
		IdleTimeout:       30 * time.Second,
		BaseContext:       func(net.Listener) context.Context { return ctx },
	}
	auditDone := make(chan struct{})
	go func() {
		defer close(auditDone)
		d.followActivity(ctx, "", &d.activity, d.activityReady)
	}()
	go func() {
		if err := server.Serve(listener); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Printf("StackBridge dashboard: %v", err)
		}
	}()
	fmt.Fprintf(os.Stderr, "StackBridge dashboard listening on http://%s\n", address)
	return func() {
		cancel()
		server.Close()
		<-auditDone
	}, nil
}

type dashboard struct {
	app           helper.App
	credentials   dashboardCredentials
	activity      dashboardActivity
	activityReady chan struct{}
}

func (d *dashboard) routes() http.Handler {
	assets, _ := fs.Sub(dashboardAssets, "dashboard")
	mux := http.NewServeMux()
	files := http.FileServerFS(assets)
	mux.Handle("GET /{$}", files)
	mux.Handle("GET /app.js", files)
	mux.Handle("GET /style.css", files)
	mux.HandleFunc("GET /api/events", d.events)
	mux.HandleFunc("GET /api/reviews", func(w http.ResponseWriter, r *http.Request) {
		items, err := d.app.PendingReviews()
		dashboardJSON(w, items, err)
	})
	mux.HandleFunc("GET /api/reviews/{id}", func(w http.ResponseWriter, r *http.Request) {
		item, err := d.app.WebReview(r.PathValue("id"))
		dashboardJSON(w, item, err)
	})
	mux.HandleFunc("POST /api/reviews/{id}", d.decide)
	mux.HandleFunc("GET /api/projects", func(w http.ResponseWriter, r *http.Request) {
		projects, _, err := d.app.Config.Projects()
		names := make([]string, 0, len(projects))
		for name := range projects {
			names = append(names, name)
		}
		dashboardJSON(w, names, err)
	})
	mux.HandleFunc("GET /api/builds/{project}", func(w http.ResponseWriter, r *http.Request) {
		project := r.PathValue("project")
		if !protocol.Project.MatchString(project) {
			http.NotFound(w, r)
			return
		}
		builds, err := d.app.RecentBuilds(project)
		dashboardJSON(w, builds, err)
	})
	mux.HandleFunc("GET /api/builds/{project}/{id}", func(w http.ResponseWriter, r *http.Request) {
		project, id := r.PathValue("project"), r.PathValue("id")
		if !protocol.Project.MatchString(project) || !protocol.ID.MatchString(id) {
			http.NotFound(w, r)
			return
		}
		var output strings.Builder
		err := d.app.BuildLogs(r.Context(), project, id, 500, false, false, &output)
		dashboardJSON(w, output.String(), err)
	})
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Referrer-Policy", "no-referrer")
		w.Header().Set("Content-Security-Policy", "default-src 'self'; frame-ancestors 'none'; base-uri 'none'; form-action 'none'")
		username, password, ok := r.BasicAuth()
		digest := sha256.Sum256([]byte(password))
		if !ok || username != d.credentials.user || subtle.ConstantTimeCompare(digest[:], d.credentials.password[:]) != 1 {
			w.Header().Set("WWW-Authenticate", `Basic realm="StackBridge", charset="UTF-8"`)
			http.Error(w, "Dashboard login required", http.StatusUnauthorized)
			return
		}
		mux.ServeHTTP(w, r)
	})
}

func dashboardJSON(w http.ResponseWriter, value any, err error) {
	switch {
	case errors.Is(err, os.ErrNotExist), errors.Is(err, helper.ErrReviewClosed):
		http.Error(w, "This item is no longer available. Refresh and try again.", http.StatusNotFound)
	case errors.Is(err, helper.ErrReviewConfirmation):
		http.Error(w, "Check the decision and required confirmations.", http.StatusBadRequest)
	case err != nil:
		log.Printf("StackBridge dashboard: %v", err)
		http.Error(w, "StackBridge could not complete the request. Check the host terminal.", http.StatusInternalServerError)
	default:
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(value)
	}
}

func (d *dashboard) decide(w http.ResponseWriter, r *http.Request) {
	// Browsers cannot send this header cross-origin without a successful
	// preflight, and this server does not allow cross-origin requests.
	if r.Header.Get("X-StackBridge-Review") != "1" || r.Header.Get("Content-Type") != "application/json" {
		http.Error(w, "Invalid review request", http.StatusForbidden)
		return
	}
	var decision struct {
		Choice, Confirmation string
		Permissions          []string
	}
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20))
	if err := decoder.Decode(&decision); err != nil || decoder.Decode(new(any)) != io.EOF {
		http.Error(w, "Invalid decision", http.StatusBadRequest)
		return
	}
	err := d.app.DecideWebReview(r.PathValue("id"), decision.Choice, decision.Confirmation, decision.Permissions, d.credentials.user)
	dashboardJSON(w, "Decision recorded", err)
}

func (d *dashboard) events(w http.ResponseWriter, r *http.Request) {
	project := r.URL.Query().Get("project")
	if project != "" && !protocol.Project.MatchString(project) {
		http.Error(w, "Invalid project name", http.StatusBadRequest)
		return
	}
	feed := &d.activity
	ready := d.activityReady
	if project != "" {
		ctx, cancel := context.WithCancel(r.Context())
		defer cancel()
		feed = &dashboardActivity{}
		ready = make(chan struct{})
		go d.followActivity(ctx, project, feed, ready)
	}
	select {
	case <-ready:
	case <-r.Context().Done():
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	controller := http.NewResponseController(w)
	ticker := time.NewTicker(2 * time.Second)
	defer ticker.Stop()
	var previous string
	first := true
	for {
		if err := controller.SetWriteDeadline(time.Now().Add(5 * time.Second)); err != nil {
			return
		}
		current := feed.snapshot()
		var err error
		if first || current != previous {
			data, _ := json.Marshal(current)
			_, err = fmt.Fprintf(w, "event: activity\ndata: %s\n\n", data)
			previous = current
			first = false
		}
		if err != nil {
			return
		}
		if _, err := io.WriteString(w, "event: refresh\ndata: {}\n\n"); err != nil || controller.Flush() != nil {
			return
		}
		select {
		case <-r.Context().Done():
			return
		case <-ticker.C:
		}
	}
}

func (d *dashboard) followActivity(ctx context.Context, project string, feed *dashboardActivity, ready chan struct{}) {
	markReady := sync.OnceFunc(func() { close(ready) })
	defer markReady()
	if err := readAudit(ctx, d.app.Config.Helper.State, project, 60, true, false, false, feed, markReady); err != nil {
		feed.Write([]byte("\nActivity feed stopped; check the host terminal.\n"))
		log.Printf("StackBridge dashboard activity: %v", err)
	}
}
