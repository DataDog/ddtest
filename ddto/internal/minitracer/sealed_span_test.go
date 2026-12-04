package minitracer

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/DataDog/ddtest/ddto/internal/citransport"
	"github.com/DataDog/ddtest/ddto/internal/thirdparty/msgp/msgp"
)

// Finishing seals the span's own event: it allocates nothing, or only the
// configuration that finish options take.
func TestFinishAllocations(t *testing.T) {
	end := time.Now()
	for _, tc := range []struct {
		options []FinishOption
		want    float64
	}{{nil, 0}, {[]FinishOption{FinishTime(end)}, 1}} {
		spans := make([]*Span, 101) // AllocsPerRun calls once more to warm up.
		for i := range spans {
			spans[i], _ = newSpan(nil, context.Background(), "test", SpanType("test"))
		}
		next := 0
		allocs := testing.AllocsPerRun(100, func() {
			spans[next].Finish(tc.options...)
			next++
		})
		if allocs != tc.want {
			t.Fatalf("Finish with %d options allocated %v objects, want %v", len(tc.options), allocs, tc.want)
		}
	}
}

func TestFinishedSpanSharesSealedMaps(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(202) }))
	defer server.Close()
	client, err := New(Config{Tags: map[string]string{"test_session_id": "10"}, Transport: citransport.Config{Endpoint: server.URL}})
	if err != nil {
		t.Fatal(err)
	}
	span, _ := client.StartSpan(context.Background(), "test", SpanType("test"), Tag("test_module_id", "20"), Tag("test_suite_id", "30"), Tag("test.name", "original"), Tag("coverage", 0.5))
	span.Finish()
	client.mu.Lock()
	event := client.events[0]
	client.mu.Unlock()
	if event.Content.SessionID != 10 || event.Content.ModuleID != 20 || event.Content.SuiteID != 30 {
		t.Fatal("lost hierarchy")
	}
	for _, key := range []string{"test_session_id", "test_module_id", "test_suite_id"} {
		if _, ok := event.Content.Meta.asMap()[key]; ok {
			t.Fatal("hierarchy duplicated in metadata")
		}
	}
	if fmt.Sprintf("%p", event.Content.Meta) != fmt.Sprintf("%p", span.event.Content.Meta) || fmt.Sprintf("%p", event.Content.Metrics) != fmt.Sprintf("%p", span.event.Content.Metrics) {
		t.Fatal("Finish copied sealed maps")
	}
	var wg sync.WaitGroup
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 100; j++ {
				span.SetTag("test.name", "changed")
				span.SetTag("coverage", 99)
				span.SetTag("test_session_id", "999")
				span.Finish()
				if v, ok := span.Meta("test.name"); !ok || v != "original" {
					t.Error("metadata changed after Finish")
				}
				if v, ok := span.Meta("test_session_id"); !ok || v != "10" {
					t.Error("hierarchy getter changed")
				}
				if v, ok := span.Metric("coverage"); !ok || v != 0.5 {
					t.Error("metric changed after Finish")
				}
			}
		}()
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		if err := client.Flush(context.Background()); err != nil {
			t.Error(err)
		}
	}()
	wg.Wait()
	if event.Content.Meta.asMap()["test.name"] != "original" || event.Content.Metrics.asMap()["coverage"] != 0.5 {
		t.Fatal("event changed after Finish")
	}
	client.mu.Lock()
	capacity := cap(client.events) + cap(client.spare)
	client.mu.Unlock()
	if capacity == 0 {
		t.Fatal("successful flush did not retain queue capacity")
	}
	if err := client.Flush(context.Background()); err != nil {
		t.Fatal(err)
	}
	client.mu.Lock()
	retained := cap(client.events) + cap(client.spare)
	client.mu.Unlock()
	if retained != capacity {
		t.Fatal("empty flush discarded queue capacity")
	}
	if err := client.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
}

// A hierarchy tag that is not an unsigned decimal cannot be a native ID field.
// dd-trace-go then leaves the value in meta; it must not leave the wire while
// the getter still returns it. Numeric IDs stay native fields only, except on
// span events, which the citestcycle schema gives no hierarchy fields: there
// every value stays in meta, as dd-trace-go leaves a span's tags.
func TestNonNumericHierarchyTagsStayInMeta(t *testing.T) {
	var payload testCycleBatch
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := msgp.Decode(r.Body, &payload); err != nil {
			t.Error(err)
		}
		w.WriteHeader(202)
	}))
	defer server.Close()
	client, err := New(Config{Transport: citransport.Config{Endpoint: server.URL}})
	if err != nil {
		t.Fatal(err)
	}
	values := map[string]string{"test_session_id": "session-a", "test_module_id": "42", "test_suite_id": ""}
	var spans []*Span
	for _, kind := range []string{"test", "span"} {
		span, _ := client.StartSpan(context.Background(), kind, SpanType(kind))
		for key, value := range values {
			span.SetTag(key, value)
		}
		span.Finish()
		spans = append(spans, span)
	}
	if err := client.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(payload.Events) != len(spans) {
		t.Fatalf("delivered %d events", len(payload.Events))
	}
	for i, event := range payload.Events {
		content := event.Content
		if session, ok := content.Meta.asMap()["test_session_id"]; !ok || session != "session-a" || content.SessionID != 0 {
			t.Fatalf("%s: session meta=%q native=%d", event.Type, session, content.SessionID)
		}
		if suite, ok := content.Meta.asMap()["test_suite_id"]; !ok || suite != "" || content.SuiteID != 0 {
			t.Fatalf("%s: empty suite meta=%q/%t native=%d", event.Type, suite, ok, content.SuiteID)
		}
		module, alias := content.Meta.asMap()["test_module_id"]
		if event.Type == "span" && (module != "42" || content.ModuleID != 0) {
			t.Fatalf("span: numeric module ID meta=%v native=%d", content.Meta, content.ModuleID)
		}
		if event.Type != "span" && (alias || content.ModuleID != 42) {
			t.Fatalf("%s: numeric module ID meta=%v native=%d", event.Type, content.Meta, content.ModuleID)
		}
		for key, want := range values {
			if got, ok := spans[i].Meta(key); !ok || got != want {
				t.Fatalf("%s: getter %s=%q/%t", event.Type, key, got, ok)
			}
		}
	}
}

func TestHierarchyTagTypeTransitions(t *testing.T) {
	span, _ := newSpan(nil, context.Background(), "test")
	const key = "test_session_id"
	span.SetTag(key, "12")
	span.SetTag(key, 7)
	if _, ok := span.Meta(key); ok {
		t.Fatal("numeric tag retained metadata")
	}
	if v, ok := span.Metric(key); !ok || v != 7 {
		t.Fatal("lost numeric tag")
	}
	span.SetTag(key, uint64(1<<60))
	if v, ok := span.Meta(key); !ok || v != "1152921504606846976" {
		t.Fatal("lost precise identifier")
	}
	if _, ok := span.Metric(key); ok {
		t.Fatal("string tag retained metric")
	}
	span.Finish()
	if v, ok := span.Meta(key); !ok || v != "1152921504606846976" {
		t.Fatal("Finish lost identifier getter")
	}
}
