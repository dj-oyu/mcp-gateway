package webui

import (
	"fmt"
	"time"

	"github.com/dj-oyu/mcp-gateway/internal/store"
)

// span is a period in one state; point is the moment something ended.
type span struct {
	Kind     string // running | blocked | unknown
	From, To time.Time
}

type point struct {
	Kind string // done | failed | closed
	At   time.Time
}

// timelineSpans turns the ordered events of one source into what the timeline draws. A running
// source that stays silent longer than stale becomes "unknown" until it is heard from again.
func timelineSpans(marks []store.AttentionMark, now time.Time, stale time.Duration) (spans []span, points []point) {
	state := ""
	var from, heard, answered time.Time // start of the bar, last event, when the human closed the wait
	draw := func(kind string, a, b time.Time) {
		if b.After(a) {
			spans = append(spans, span{kind, a, b})
		}
	}
	// until extends the current state to t.
	until := func(t time.Time, ends bool) {
		switch state {
		case "blocked":
			if !ends {
				return
			}
			if !answered.IsZero() && answered.Before(t) {
				t = answered
			}
			draw("blocked", from, t)
		case "running":
			if lost := heard.Add(stale); t.After(lost) {
				draw("running", from, lost)
				draw("unknown", lost, t)
				from = t
			} else if ends {
				draw("running", from, t)
			}
		}
	}
	for _, m := range marks {
		at := m.OccurredAt
		changes := m.Kind != "info" && (m.Kind != "running" || state != "running")
		until(at, changes)
		heard = at
		if !changes {
			continue
		}
		state, from, answered = m.Kind, at, m.HumanResolvedAt
		if state != "running" && state != "blocked" {
			points = append(points, point{state, at})
		}
	}
	until(now, true)
	return spans, points
}

// The axis has seven equal parts: six for the window and one for what is expected next.
const axisPast = 6

const timelineSources = 30

type shape struct {
	Kind, Title string
	X, Width    string // percent of the axis
}

type timelineRow struct {
	Source        store.AttentionSource
	Place         string
	State         string // display state, "unknown" included
	Since         time.Time
	ExpectedAt    time.Time
	Spans, Points []shape
}

type timeline struct {
	Hours int
	Ticks []time.Time // left edges of the six past parts
	Rows  []timelineRow
	More  bool
}

func buildTimeline(sources []store.AttentionSource, marks map[string][]store.AttentionMark, now time.Time, hours int, stale time.Duration) timeline {
	window := time.Duration(hours) * time.Hour
	start := now.Add(-window)
	end := now.Add(window / axisPast)
	tl := timeline{Hours: hours}
	for i := range axisPast {
		tl.Ticks = append(tl.Ticks, start.Add(window*time.Duration(i)/axisPast))
	}
	if tl.More = len(sources) > timelineSources; tl.More {
		sources = sources[:timelineSources]
	}
	percent := func(d time.Duration) string {
		return fmt.Sprintf("%.2f%%", 100*float64(d)/float64(end.Sub(start)))
	}
	bar := func(kind, title string, from, to time.Time) (shape, bool) {
		if from.Before(start) {
			from = start
		}
		if to.After(end) {
			to = end
		}
		if !to.After(from) {
			return shape{}, false
		}
		// Even the shortest wait stays visible.
		return shape{kind, title, percent(from.Sub(start)), percent(max(to.Sub(from), window/400))}, true
	}
	for _, src := range sources {
		row := timelineRow{Source: src, Place: place(src.SourceID), State: src.State, Since: src.StateAt}
		switch {
		case src.StateAt.IsZero():
			row.State, row.Since = "info", src.LastEventAt
		case src.State == "running" && now.Sub(src.LastEventAt) > stale:
			row.State, row.Since = "unknown", src.LastEventAt
		}
		events := marks[src.SourceID]
		spans, points := timelineSpans(events, now, stale)
		for _, sp := range spans {
			if b, ok := bar(sp.Kind, kindNames[sp.Kind]+" "+duration(sp.To.Sub(sp.From)), sp.From, sp.To); ok {
				row.Spans = append(row.Spans, b)
			}
		}
		for _, p := range points {
			if !p.At.Before(start) {
				row.Points = append(row.Points, shape{Kind: p.Kind, Title: kindNames[p.Kind], X: percent(p.At.Sub(start))})
			}
		}
		// Only the newest event speaks about the future.
		if n := len(events); n > 0 && (row.State == "running" || row.State == "blocked") && events[n-1].ExpectedAt.After(now) {
			row.ExpectedAt = events[n-1].ExpectedAt
			if b, ok := bar("expected", "見込み", now, row.ExpectedAt); ok {
				row.Spans = append(row.Spans, b)
			}
		}
		tl.Rows = append(tl.Rows, row)
	}
	return tl
}

func duration(d time.Duration) string {
	switch {
	case d < time.Minute:
		return "1分未満"
	case d < time.Hour:
		return fmt.Sprintf("%d分", int(d/time.Minute))
	case d < 48*time.Hour:
		if m := int(d/time.Minute) % 60; m > 0 && d < 10*time.Hour {
			return fmt.Sprintf("%d時間%d分", int(d/time.Hour), m)
		}
		return fmt.Sprintf("%d時間", int(d/time.Hour))
	default:
		return fmt.Sprintf("%d日", int(d/(24*time.Hour)))
	}
}
