package dialect

import (
	"bufio"
	"io"
	"strings"
	"testing"

	"github.com/ZevZev-AI/zevroute/internal/config"
	"github.com/ZevZev-AI/zevroute/internal/mapping"
	"github.com/ZevZev-AI/zevroute/internal/outcome"
)

func TestNDJSONReader(t *testing.T) {
	r := &ndjsonReader{r: bufio.NewReaderSize(strings.NewReader("{\"a\":1}\r\n\n  \n{\"b\":"+strings.Repeat("2", 40)+"}\n{\"c\":3}"), 16)}
	for _, want := range []string{`{"a":1}`, `{"b":` + strings.Repeat("2", 40) + `}`, `{"c":3}`} {
		ev, err := r.next()
		if err != nil || string(ev.data) != want {
			t.Fatalf("event = %q %v, want %q", ev.data, err, want)
		}
	}
	if _, err := r.next(); err != io.EOF {
		t.Fatalf("end = %v", err)
	}
	big := &ndjsonReader{r: bufio.NewReader(strings.NewReader(strings.Repeat("x", maxNDJSONLine+10)))}
	if _, err := big.next(); err == nil || err == io.EOF {
		t.Fatalf("oversized line: %v", err)
	}
}

func mpath(t *testing.T, s string) mapping.Path {
	t.Helper()
	p, err := mapping.ParsePath(s, true)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func runEvents(tr translator, lines ...string) (frames []string, fail *Result, done bool) {
	for _, l := range lines {
		fs, f, d := tr.event(sseEvent{data: []byte(l)})
		for _, x := range fs {
			frames = append(frames, string(x))
		}
		if f != nil || d {
			return frames, f, d
		}
	}
	return frames, nil, false
}

func TestGenericStreamEnds(t *testing.T) {
	// A finish_reason path without done_when: the stream ends at the reason.
	d := &config.CDialect{Family: config.FamilyGenericJSON, StreamText: mpath(t, "$.t[*]"), StreamFinish: mpath(t, "$.why"),
		FinishMap: map[string]string{"MAX": "length"}}
	frames, fail, done := runEvents(genericFamily{d: d}.newStream("m"), `{"t":["a","b"]}`, `{"t":[],"why":"MAX"}`)
	if fail != nil || !done || len(frames) != 3 || !strings.Contains(frames[0], `"content":"ab"`) ||
		!strings.Contains(frames[1], `"finish_reason":"length"`) || frames[2] != string(doneFrame) {
		t.Fatalf("frames = %q %v %v", frames, fail, done)
	}
	tr := genericFamily{d: d}.newStream("m")
	runEvents(tr, `{"t":["a"]}`)
	if _, ok := tr.finish(); ok {
		t.Fatal("EOF before the finish reason must be a broken stream")
	}

	// No end marker at all: EOF ends the stream with stop.
	plain := &config.CDialect{Family: config.FamilyGenericJSON, StreamText: mpath(t, "$.t")}
	tr = genericFamily{d: plain}.newStream("m")
	if _, _, done := runEvents(tr, `{"t":"x"}`); done {
		t.Fatal("done without a marker")
	}
	if fs, ok := tr.finish(); !ok || len(fs) != 2 || !strings.Contains(string(fs[0]), `"finish_reason":"stop"`) {
		t.Fatalf("finish = %q %v", fs, ok)
	}

	// A content-filter finish before any text is a refusal.
	tr = genericFamily{d: d}.newStream("m")
	d.FinishMap["SAFETY"] = "content_filter"
	runEvents(tr, `{"why":"SAFETY"}`)
	if !tr.filtered() || tr.started() {
		t.Fatal("refusal not reported")
	}

	// Non-string text is invalid output.
	if _, fail, _ := runEvents(genericFamily{d: plain}.newStream("m"), `{"t":5}`); fail == nil || fail.Class != outcome.InvalidOutput {
		t.Fatalf("non-string text: %+v", fail)
	}

	// done_when with a field the event lacks is "not done".
	cond, err := mapping.CompileEvent("event.status == 'complete'")
	if err != nil {
		t.Fatal(err)
	}
	withDone := &config.CDialect{Family: config.FamilyGenericJSON, StreamText: mpath(t, "$.t"), StreamDone: cond}
	if _, fail, done := runEvents(genericFamily{d: withDone}.newStream("m"), `{"t":"x"}`, `{"t":"y"}`); fail != nil || done {
		t.Fatalf("missing field: %v %v", fail, done)
	}
	if _, _, done := runEvents(genericFamily{d: withDone}.newStream("m"), `{"t":"x"}`, `{"status":"complete"}`); !done {
		t.Fatal("done_when not honoured")
	}
}
