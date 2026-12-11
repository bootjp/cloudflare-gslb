// Package webui serves the operator interface for shared priority orders.
package webui

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"embed"
	"encoding/hex"
	"errors"
	"html/template"
	"log"
	"net/http"
	"strconv"
	"time"

	"github.com/bootjp/cloudflare-gslb/pkg/priority"
)

//go:embed index.html style.css order.js
var assets embed.FS

const resetAction = "reset"

var index = template.Must(template.ParseFS(assets, "index.html"))

type application struct {
	store   *priority.Store
	records []priority.Record
	byID    map[string]priority.Record
	csrf    string
	dryRun  bool
}

type card struct {
	Record     priority.Record
	Groups     []priority.Group
	State      priority.State
	NeedsReset bool
}

type page struct {
	Cards   []card
	CSRF    string
	DryRun  bool
	Message string
}

func New(store *priority.Store, records []priority.Record, password string, dryRun bool) (http.Handler, error) {
	if store == nil || password == "" {
		return nil, errors.New("web UI requires PostgreSQL and GSLB_WEB_PASSWORD")
	}
	digest := sha256.Sum256([]byte(password))
	token := hmac.New(sha256.New, []byte(password))
	token.Write([]byte("cloudflare-gslb priority order form"))
	app := &application{
		store: store, records: records, byID: make(map[string]priority.Record, len(records)),
		csrf: hex.EncodeToString(token.Sum(nil)), dryRun: dryRun,
	}
	for _, record := range records {
		app.byID[record.ID] = record
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /{$}", app.show)
	mux.HandleFunc("POST /records/{id}", app.update)
	files := http.FileServerFS(assets)
	mux.Handle("GET /style.css", files)
	mux.Handle("GET /order.js", files)
	protected := http.NewCrossOriginProtection().Handler(mux)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Content-Security-Policy", "default-src 'none'; style-src 'self'; script-src 'self'; base-uri 'none'; frame-ancestors 'none'; form-action 'self'")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		username, supplied, ok := r.BasicAuth()
		actual := sha256.Sum256([]byte(supplied))
		if !ok || username != "admin" || subtle.ConstantTimeCompare(actual[:], digest[:]) != 1 {
			w.Header().Set("WWW-Authenticate", `Basic realm="GSLB", charset="UTF-8"`)
			http.Error(w, "Authentication required.", http.StatusUnauthorized)
			return
		}
		protected.ServeHTTP(w, r)
	}), nil
}

func (a *application) show(w http.ResponseWriter, r *http.Request) {
	var message string
	switch r.URL.Query().Get("result") {
	case "saved":
		message = "優先順位を保存しました。次のヘルスチェックから使われます。"
	case resetAction:
		message = "設定ファイルの優先順位に戻しました。"
	}
	a.render(w, r, http.StatusOK, message)
}

func (a *application) render(w http.ResponseWriter, r *http.Request, status int, message string) {
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()
	view := page{CSRF: a.csrf, DryRun: a.dryRun, Message: message, Cards: make([]card, 0, len(a.records))}
	for _, record := range a.records {
		state, err := a.store.Read(ctx, record)
		if err != nil {
			log.Printf("Read priorities for %s: %v", record.Origin.Name, err)
			http.Error(w, "Could not load priorities from PostgreSQL.", http.StatusServiceUnavailable)
			return
		}
		entry := card{Record: record, State: state, Groups: record.Groups}
		if err := record.CheckState(state); err != nil {
			entry.NeedsReset = true
		} else if state.Order != nil {
			entry.Groups = orderedGroups(record.Groups, state.Order)
		}
		view.Cards = append(view.Cards, entry)
	}

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	if err := index.Execute(w, view); err != nil {
		log.Printf("Render Web UI: %v", err)
	}
}

func orderedGroups(groups []priority.Group, order []int) []priority.Group {
	byPriority := make(map[int]priority.Group, len(groups))
	for _, group := range groups {
		byPriority[group.Priority] = group
	}
	ordered := make([]priority.Group, 0, len(order))
	for _, id := range order {
		ordered = append(ordered, byPriority[id])
	}
	return ordered
}

type change struct {
	revision int64
	order    []int
	result   string
}

func (a *application) parseChange(r *http.Request, record priority.Record) (change, error) {
	if err := r.ParseForm(); err != nil {
		return change{}, err
	}
	if !hmac.Equal([]byte(r.PostForm.Get("csrf")), []byte(a.csrf)) {
		return change{}, errors.New("invalid form token")
	}
	revision, err := strconv.ParseInt(r.PostForm.Get("revision"), 10, 64)
	if err != nil || revision < 0 {
		return change{}, errors.New("invalid revision")
	}
	switch r.PostForm.Get("action") {
	case resetAction:
		return change{revision: revision, result: resetAction}, nil
	case "save":
		if len(record.Groups) < 2 {
			return change{}, priority.ErrInvalidOrder
		}
		order, err := parseOrder(r.PostForm["group"], record)
		return change{revision: revision, order: order, result: "saved"}, err
	default:
		return change{}, errors.New("invalid action")
	}
}

func parseOrder(values []string, record priority.Record) ([]int, error) {
	order := make([]int, 0, len(values))
	for _, value := range values {
		id, err := strconv.Atoi(value)
		if err != nil {
			return nil, priority.ErrInvalidOrder
		}
		order = append(order, id)
	}
	return order, record.ValidateOrder(order)
}

func (a *application) update(w http.ResponseWriter, r *http.Request) {
	record, ok := a.byID[r.PathValue("id")]
	if !ok {
		http.NotFound(w, r)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 64<<10)
	change, err := a.parseChange(r, record)
	if err != nil {
		http.Error(w, "Invalid priority change. Reload the page and try again.", http.StatusBadRequest)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 25*time.Second)
	defer cancel()
	err = a.store.Save(ctx, record, change.revision, change.order)
	switch {
	case err == nil:
		http.Redirect(w, r, "/?result="+change.result+"#record-"+record.ID, http.StatusSeeOther)
	case errors.Is(err, priority.ErrConflict):
		a.render(w, r, http.StatusConflict, "別の操作で優先順位が更新されました。表示された順序を確認して、やり直してください。")
	case errors.Is(err, priority.ErrConfigChanged):
		a.render(w, r, http.StatusConflict, "候補が変わりました。設定ファイルの順序に戻してから並べ替えてください。")
	default:
		log.Printf("Save priorities for %s: %v", record.Origin.Name, err)
		http.Error(w, "Could not confirm the change. Reload the page to check the saved order.", http.StatusServiceUnavailable)
	}
}
