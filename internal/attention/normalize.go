package attention

import (
	"encoding/json"
	"fmt"
	"maps"
	"mime"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/dj-oyu/mcp-gateway/internal/store"
)

// Limits of the common format (docs/spec/06-attention.md §4).
const (
	maxTextRunes    = 280
	maxBodyBytes    = 64 * 1024
	maxRefRunes     = 256
	maxLabelRunes   = 64
	maxSessionRunes = 128
	missingText     = "内容の記載なし"
	clockTolerance  = 5 * time.Minute
)

// Times before this come from a device whose clock was never set (1970-based uptime).
var oldestPlausible = time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC).Unix()

var (
	idRe   = regexp.MustCompile(`^[0-9a-f]{32}$`)
	nameRe = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,31}$`)
)

var knownFields = map[string]bool{
	"id": true, "kind": true, "needs": true, "text": true, "body": true,
	"content_type": true, "ref": true, "expected_at": true, "occurred_at": true,
}

// Warning tells the sender what was repaired and how to write it next time.
type Warning struct {
	Code    string `json:"code"`
	Field   string `json:"field"`
	Message string `json:"message"`
}

// Rejected explains why a notification was refused. Reason never contains received content.
type Rejected struct {
	Status     int // HTTP status
	Reason     string
	RetryAfter time.Duration
}

func (r *Rejected) Error() string { return r.Reason }

func badRequest(reason string) *Rejected { return &Rejected{Status: 400, Reason: reason} }

// Source identifies who the notification is about: <Node>/<Client>/<Session>.
type Source struct {
	Node, Client, Session, Label string
}

func (s Source) id() string { return s.Node + "/" + s.Client + "/" + s.Session }

type fields map[string]json.RawMessage

// present reports whether the field carries a value; null means omitted.
func (f fields) present(name string) bool {
	raw, ok := f[name]
	return ok && string(raw) != "null"
}

// str returns the string value; ok is false for any other JSON type.
func (f fields) str(name string) (v string, ok bool) {
	ok = f.present(name) && json.Unmarshal(f[name], &v) == nil
	return v, ok
}

// unix returns a plausible Unix time in seconds that is not after latest.
func (f fields) unix(name string, latest int64) (int64, bool) {
	var v float64
	if !f.present(name) || json.Unmarshal(f[name], &v) != nil || v < float64(oldestPlausible) || v > float64(latest) {
		return 0, false
	}
	return int64(v), true
}

// normalizer turns a received JSON object into a store event, collecting warnings on the way.
type normalizer struct {
	in       fields
	now      time.Time
	warnings []Warning
}

func (n *normalizer) warn(code, field, format string, args ...any) {
	n.warnings = append(n.warnings, Warning{Code: code, Field: field, Message: fmt.Sprintf(format, args...)})
}

func parseFields(raw []byte) (fields, *Rejected) {
	var in fields
	if err := json.Unmarshal(raw, &in); err != nil || in == nil {
		return nil, badRequest("本文を JSON オブジェクトとして読めません")
	}
	return in, nil
}

// source reads the self-declared source of a trusted relay (node agent).
func (n *normalizer) source() (Source, *Rejected) {
	const advice = `source が必要です。例: {"node":"win11-dev","client":"codex","session":"セッションID","label":"表示名"}`
	var src fields
	if !n.in.present("source") || json.Unmarshal(n.in["source"], &src) != nil {
		return Source{}, badRequest(advice)
	}
	var s Source
	s.Node, _ = src.str("node")
	s.Client, _ = src.str("client")
	s.Session, _ = src.str("session")
	if !nameRe.MatchString(s.Node) || !nameRe.MatchString(s.Client) || s.Session == "" ||
		utf8.RuneCountInString(s.Session) > maxSessionRunes || strings.ContainsFunc(s.Session, unicode.IsControl) {
		return Source{}, badRequest(advice)
	}
	if s.Node == "mcp" || s.Node == "device" {
		return Source{}, badRequest("source.node の mcp と device は予約されています")
	}
	for _, name := range slices.Sorted(maps.Keys(src)) {
		if !slices.Contains([]string{"node", "client", "session", "label"}, name) {
			n.unknownField("source." + name)
		}
	}
	label, ok := src.str("label")
	if src.present("label") && !ok {
		n.warn("field_ignored", "source.label", "source.label は文字列で指定してください")
	}
	s.Label = n.truncateRunes("source.label", label, maxLabelRunes)
	return s, nil
}

func (n *normalizer) unknownField(name string) {
	shown := name
	if r := []rune(name); len(r) > 64 {
		shown = string(r[:64]) + "…"
	}
	n.warn("field_ignored", shown, "知らない項目なので無視しました。項目名を確認してください")
}

func (n *normalizer) truncateRunes(field, v string, limit int) string {
	r := []rune(v)
	if len(r) <= limit {
		return v
	}
	n.warn("field_truncated", field, "%d 文字に切り詰めました。%d 文字以内にしてください", limit, limit)
	return string(r[:limit])
}

// event applies the repair rules of §4.1. Only `kind` can cause a rejection here.
func (n *normalizer) event() (store.AttentionEvent, *Rejected) {
	ev := store.AttentionEvent{ContentType: "text/plain"}
	ev.Kind, _ = n.in.str("kind")
	opens, needsText := false, false
	switch ev.Kind {
	case "blocked", "failed", "done":
		opens, needsText = true, true
	case "info":
		needsText = true
	case "running", "closed":
	default:
		return ev, badRequest("kind は running / blocked / failed / done / info / closed のどれかにしてください")
	}

	for _, name := range slices.Sorted(maps.Keys(n.in)) {
		if !knownFields[name] {
			n.unknownField(name)
		}
	}

	id, ok := n.in.str("id")
	if ok = ok && idRe.MatchString(id); ok {
		ev.EventID = id
	} else {
		ev.EventID = randomHex(16)
		if n.in.present("id") {
			n.warn("id_replaced", "id", "id は小文字 16 進 32 桁にしてください。付け直したため、再送時に重複と判定できません")
		}
	}

	if opens {
		ev.Needs = "review"
		if ev.Kind == "blocked" {
			ev.Needs = "decide"
		}
	}
	if n.in.present("needs") {
		needs, _ := n.in.str("needs")
		switch needs {
		case "decide", "review", "hands", "info":
			ev.Needs = needs
		default:
			n.warn("needs_defaulted", "needs", "needs は decide / review / hands / info のどれかにしてください。既定値を使いました")
		}
	}

	body, ok := n.in.str("body")
	if n.in.present("body") && !ok {
		n.warn("field_ignored", "body", "body は文字列で指定してください")
	}
	if len(body) > maxBodyBytes {
		body = strings.ToValidUTF8(body[:maxBodyBytes], "")
		n.warn("field_truncated", "body", "64 KiB に切り詰めました。要点だけを送ってください")
	}
	if n.in.present("content_type") {
		ct, _ := n.in.str("content_type")
		ct, _, _ = mime.ParseMediaType(ct)
		switch ct {
		case "text/plain", "text/markdown", "application/json":
			ev.ContentType = ct
		default:
			n.warn("content_type_defaulted", "content_type", "text/plain / text/markdown / application/json だけが使えます。text/plain として扱いました")
		}
	}

	text, _ := n.in.str("text")
	if strings.TrimSpace(text) == "" {
		text = ""
		if needsText {
			text = missingText
			n.warn("text_missing", "text", "text がないため定型文で補いました。次回は何をしてほしいかを書いてください")
		}
	}
	if r := []rune(text); len(r) > maxTextRunes {
		if body == "" {
			body, ev.ContentType = text, "text/plain"
			if len(body) > maxBodyBytes {
				body = strings.ToValidUTF8(body[:maxBodyBytes], "")
			}
		}
		text = string(r[:maxTextRunes])
		n.warn("text_truncated", "text", "%d 文字に切り詰めました。text は短くし、詳細は body に書いてください", maxTextRunes)
	}
	ev.Text, ev.Body = text, body

	ref, ok := n.in.str("ref")
	if n.in.present("ref") && !ok {
		n.warn("field_ignored", "ref", "ref は文字列で指定してください")
	}
	ev.Ref = n.truncateRunes("ref", ref, maxRefRunes)

	if n.in.present("expected_at") {
		// Ten years ahead also catches milliseconds sent by mistake.
		if at, ok := n.in.unix("expected_at", n.now.AddDate(10, 0, 0).Unix()); ok {
			ev.ExpectedAt = time.Unix(at, 0)
		} else {
			n.warn("field_ignored", "expected_at", "expected_at は Unix 秒で指定してください")
		}
	}
	if n.in.present("occurred_at") {
		// The store clamps smaller drifts silently.
		if at, ok := n.in.unix("occurred_at", n.now.Add(clockTolerance).Unix()-1); ok {
			ev.OccurredAt = time.Unix(at, 0)
		} else {
			n.warn("time_replaced", "occurred_at", "時刻が正しくないため受信時刻にしました。時計を合わせるか、occurred_at を省略してください")
		}
	}
	return ev, nil
}
