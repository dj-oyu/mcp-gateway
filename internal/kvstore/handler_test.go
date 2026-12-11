package kvstore

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/dj-oyu/mcp-gateway/internal/store"
)

func setupTestMux(t *testing.T, token string) *http.ServeMux {
	t.Helper()
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	fixed := time.Date(2026, 12, 12, 3, 0, 0, 0, time.UTC)
	h := NewHandler(Config{
		Store:         st,
		InternalToken: token,
		Clock:         func() time.Time { return fixed },
	})
	mux := http.NewServeMux()
	h.RegisterInternalRoutes(mux)
	return mux
}

func TestKVStoreAuthRequired(t *testing.T) {
	mux := setupTestMux(t, "secret-token")

	req := httptest.NewRequest(http.MethodGet, "/internal/kv/test.ns", nil)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 without token, got %d", rec.Code)
	}
}

func TestKVStoreCRUDAndBatchIsolation(t *testing.T) {
	token := "kv-token"
	mux := setupTestMux(t, token)

	// PUT arbitrary JSON into namespace A
	putBody := `{"updated_by":"host-a","value":{"hello":"world","count":42}}`
	req := httptest.NewRequest(http.MethodPut, "/internal/kv/app.alpha/item:1", bytes.NewBufferString(putBody))
	req.Header.Set("Authorization", "Bearer "+token)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("put status=%d body=%s", rec.Code, rec.Body.String())
	}

	// GET single key
	req = httptest.NewRequest(http.MethodGet, "/internal/kv/app.alpha/item:1", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("get status=%d body=%s", rec.Code, rec.Body.String())
	}
	var getResp struct {
		OK   bool          `json:"ok"`
		Item store.KVEntry `json:"item"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &getResp); err != nil {
		t.Fatalf("decode get: %v", err)
	}
	if !getResp.OK || getResp.Item.Key != "item:1" || getResp.Item.UpdatedBy != "host-a" {
		t.Fatalf("unexpected get item: %+v", getResp)
	}

	// BATCH upsert in namespace B (completely independent of namespace A)
	batchBody := map[string]any{
		"updated_by": "win-pc",
		"items": []map[string]any{
			{
				"key":   "usb:303a:1001:1C:64:65:00:25:BB",
				"value": map[string]any{"device_id": "esp32_3", "target": "esp32s3"},
			},
			{
				"key":   "usb:303a:0020:1C:29:04:D1:1E:4C",
				"value": map[string]any{"device_id": "esp32_p4", "target": "esp32p4"},
			},
		},
	}
	raw, _ := json.Marshal(batchBody)
	req = httptest.NewRequest(http.MethodPost, "/internal/kv/esp-device-broker.devices/batch", bytes.NewReader(raw))
	req.Header.Set("Authorization", "Bearer "+token)
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("batch status=%d body=%s", rec.Code, rec.Body.String())
	}
	var batchResp struct {
		OK      bool            `json:"ok"`
		Updated []store.KVEntry `json:"updated"`
		Items   []store.KVEntry `json:"items"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &batchResp); err != nil {
		t.Fatalf("decode batch: %v", err)
	}
	if !batchResp.OK || len(batchResp.Updated) != 2 || len(batchResp.Items) != 2 {
		t.Fatalf("unexpected batch resp: %+v", batchResp)
	}

	// Prefix filter on LIST
	req = httptest.NewRequest(http.MethodGet, "/internal/kv/esp-device-broker.devices?prefix=usb:303a:0020:", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("list status=%d body=%s", rec.Code, rec.Body.String())
	}
	var listResp struct {
		OK    bool            `json:"ok"`
		Items []store.KVEntry `json:"items"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &listResp); err != nil {
		t.Fatalf("decode list: %v", err)
	}
	if len(listResp.Items) != 1 || listResp.Items[0].Key != "usb:303a:0020:1C:29:04:D1:1E:4C" {
		t.Fatalf("unexpected filtered items: %+v", listResp.Items)
	}

	// DELETE key
	req = httptest.NewRequest(http.MethodDelete, "/internal/kv/app.alpha/item:1", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("delete status=%d", rec.Code)
	}

	// Second DELETE returns 404
	req = httptest.NewRequest(http.MethodDelete, "/internal/kv/app.alpha/item:1", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("expected 404 on second delete, got %d", rec.Code)
	}
}
