package kvstore

import (
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/dj-oyu/mcp-gateway/internal/store"
)

const (
	maxValueBytes = 64 * 1024
	maxBatchItems = 64
	maxBodyBytes  = 512 * 1024
)

var (
	validNamespaceRe = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,63}$`)
	validKeyRe       = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:@-]{0,127}$`)
)

type Config struct {
	Store         *store.Store
	InternalToken string
	Clock         func() time.Time
}

// Handler exposes a server-agnostic namespaced JSON key-value store on the internal listener.
type Handler struct {
	store         *store.Store
	internalToken string
	now           func() time.Time
}

func NewHandler(cfg Config) *Handler {
	clock := cfg.Clock
	if clock == nil {
		clock = time.Now
	}
	return &Handler{
		store:         cfg.Store,
		internalToken: cfg.InternalToken,
		now:           clock,
	}
}

func (h *Handler) RegisterInternalRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /internal/kv/{namespace}", h.requireInternalAuth(h.handleList))
	mux.HandleFunc("POST /internal/kv/{namespace}/batch", h.requireInternalAuth(h.handleBatch))
	mux.HandleFunc("GET /internal/kv/{namespace}/{key}", h.requireInternalAuth(h.handleGet))
	mux.HandleFunc("PUT /internal/kv/{namespace}/{key}", h.requireInternalAuth(h.handlePut))
	mux.HandleFunc("DELETE /internal/kv/{namespace}/{key}", h.requireInternalAuth(h.handleDelete))
}

func (h *Handler) requireInternalAuth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, req *http.Request) {
		if h.internalToken != "" {
			authz := req.Header.Get("Authorization")
			got := strings.TrimPrefix(authz, "Bearer ")
			if !strings.HasPrefix(authz, "Bearer ") || subtle.ConstantTimeCompare([]byte(got), []byte(h.internalToken)) != 1 {
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			}
		}
		next(w, req)
	}
}

func validNamespace(ns string) bool {
	return validNamespaceRe.MatchString(ns) && !strings.Contains(ns, "..")
}

func validKey(key string) bool {
	return validKeyRe.MatchString(key) && !strings.Contains(key, "..")
}

func validUpdatedBy(s string) bool {
	return len(s) <= 128 && !strings.ContainsAny(s, "\x00\r\n")
}

func validateValue(raw json.RawMessage) bool {
	return len(raw) > 0 && len(raw) <= maxValueBytes && json.Valid(raw)
}

type putRequest struct {
	Value     json.RawMessage `json:"value"`
	UpdatedBy string          `json:"updated_by,omitempty"`
}

type batchItemRequest struct {
	Key   string          `json:"key"`
	Value json.RawMessage `json:"value"`
}

type batchRequest struct {
	UpdatedBy string             `json:"updated_by,omitempty"`
	Items     []batchItemRequest `json:"items"`
}

func (h *Handler) handleList(w http.ResponseWriter, req *http.Request) {
	ns := req.PathValue("namespace")
	if !validNamespace(ns) {
		http.Error(w, "invalid namespace", http.StatusBadRequest)
		return
	}
	prefix := req.URL.Query().Get("prefix")
	items, err := h.store.ListKV(req.Context(), ns, prefix)
	if err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"ok":        true,
		"namespace": ns,
		"items":     items,
	})
}

func (h *Handler) handleGet(w http.ResponseWriter, req *http.Request) {
	ns := req.PathValue("namespace")
	key := req.PathValue("key")
	if !validNamespace(ns) || !validKey(key) {
		http.Error(w, "invalid namespace or key", http.StatusBadRequest)
		return
	}
	entry, err := h.store.GetKV(req.Context(), ns, key)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			http.Error(w, "not found", http.StatusNotFound)
			return
		}
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"ok":   true,
		"item": entry,
	})
}

func (h *Handler) handlePut(w http.ResponseWriter, req *http.Request) {
	ns := req.PathValue("namespace")
	key := req.PathValue("key")
	if !validNamespace(ns) || !validKey(key) {
		http.Error(w, "invalid namespace or key", http.StatusBadRequest)
		return
	}
	var body putRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, req.Body, maxValueBytes+4096)).Decode(&body); err != nil {
		http.Error(w, fmt.Sprintf("invalid json: %v", err), http.StatusBadRequest)
		return
	}
	if !validateValue(body.Value) || !validUpdatedBy(body.UpdatedBy) {
		http.Error(w, "invalid value or updated_by", http.StatusBadRequest)
		return
	}
	entry, err := h.store.PutKV(req.Context(), ns, key, body.Value, strings.TrimSpace(body.UpdatedBy), h.now())
	if err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"ok":   true,
		"item": entry,
	})
}

func (h *Handler) handleBatch(w http.ResponseWriter, req *http.Request) {
	ns := req.PathValue("namespace")
	if !validNamespace(ns) {
		http.Error(w, "invalid namespace", http.StatusBadRequest)
		return
	}
	var body batchRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, req.Body, maxBodyBytes)).Decode(&body); err != nil {
		http.Error(w, fmt.Sprintf("invalid json: %v", err), http.StatusBadRequest)
		return
	}
	if len(body.Items) > maxBatchItems || !validUpdatedBy(body.UpdatedBy) {
		http.Error(w, "invalid batch request", http.StatusBadRequest)
		return
	}
	items := make([]store.KVUpsertItem, 0, len(body.Items))
	for _, it := range body.Items {
		if !validKey(it.Key) || !validateValue(it.Value) {
			http.Error(w, "invalid item key or value", http.StatusBadRequest)
			return
		}
		items = append(items, store.KVUpsertItem{Key: it.Key, Value: it.Value})
	}
	updated, err := h.store.PutKVBatch(req.Context(), ns, items, strings.TrimSpace(body.UpdatedBy), h.now())
	if err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	all, err := h.store.ListKV(req.Context(), ns, "")
	if err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"ok":        true,
		"namespace": ns,
		"updated":   updated,
		"items":     all,
	})
}

func (h *Handler) handleDelete(w http.ResponseWriter, req *http.Request) {
	ns := req.PathValue("namespace")
	key := req.PathValue("key")
	if !validNamespace(ns) || !validKey(key) {
		http.Error(w, "invalid namespace or key", http.StatusBadRequest)
		return
	}
	if err := h.store.DeleteKV(req.Context(), ns, key); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			http.Error(w, "not found", http.StatusNotFound)
			return
		}
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
