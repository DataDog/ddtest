package minitracer

import (
	"context"
	"encoding/binary"
	"encoding/hex"
	"strconv"
	"sync/atomic"
	_ "unsafe" // compiler hooks use go:linkname without importing the SDK

	infra "github.com/DataDog/ddtest/ddto/internal/thirdparty/dd-trace-go"
	"github.com/DataDog/ddtest/ddto/internal/thirdparty/dd-trace-go/log"
	"github.com/DataDog/ddtest/ddto/propagation"
)

type sdkTestScopeKey struct{}
type sdkTestScope struct{ test *Span }
type sdkMirror struct {
	span  *Span
	scope *sdkTestScope
	// adopted: the SDK span joined its test's trace, its copy has the SDK's
	// span ID, and the SDK does not deliver it to APM.
	adopted bool
}
type sdkMirrorDelivery struct {
	client *Client
	event  *ciEvent
}

var sdkMirrorEnabled atomic.Bool

// apmSpansEnabled is DD_CIVISIBILITY_APM_SPANS_ENABLED. By default an SDK span
// that Mini copies under a test joins the test's trace, with the ciapp-test
// origin that services it calls inherit, and only its copy is delivered, to
// Test Optimization. true keeps the SDK span unchanged and delivered to APM,
// with a copy of Mini's own identity.
var apmSpansEnabled atomic.Bool

// SDKMirrorEnabled is set by the compiled SDK hook during package initialization.
// Mini-only binaries skip native context binding and its allocations entirely.
func SDKMirrorEnabled() bool { return sdkMirrorEnabled.Load() }

//go:linkname sdkMirrorEnable
func sdkMirrorEnable() {
	apmSpansEnabled.Store(infra.BoolEnv("DD_CIVISIBILITY_APM_SPANS_ENABLED", false))
	sdkMirrorEnabled.Store(true)
}

// ContextWithTest binds the native cancellation lifetime to a CI test. SDK
// copies inherit this scope; the full SDK never reads our propagation key.
func ContextWithTest(ctx context.Context, test *Span) context.Context {
	if test == nil {
		return ctx
	}
	return propagation.WithContext(context.WithValue(ctx, sdkTestScopeKey{}, &sdkTestScope{test}), test.identity)
}

// sdkMirrorStart is called after the SDK has selected its own parent. The
// opaque state lives in the SDK SpanContext, which survives span pooling.
//
//go:linkname sdkMirrorStart
func sdkMirrorStart(ctx context.Context, parent any, name string) any {
	var scope *sdkTestScope
	if ctx != nil {
		scope, _ = ctx.Value(sdkTestScopeKey{}).(*sdkTestScope)
	}
	previous, _ := parent.(*sdkMirror)
	if scope == nil && previous != nil {
		scope = previous.scope
	}
	if scope == nil || scope.test.client == nil {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if previous != nil && previous.scope == scope {
		ctx = propagation.WithContext(ctx, previous.span.identity)
	} else if identity, ok := propagation.FromContext(ctx); !ok || identity.TraceID != scope.test.identity.TraceID {
		ctx = propagation.WithContext(ctx, scope.test.identity)
	}
	span, _ := newSpan(scope.test.client, ctx, name)
	// Test defaults are immutable. Read hierarchy under its lock because tests
	// may finish concurrently with child creation; never retain their maps.
	scope.test.mu.Lock()
	span.event.common = scope.test.event.common
	span.hierarchy, span.hierarchySet = scope.test.hierarchy, scope.test.hierarchySet
	scope.test.mu.Unlock()
	return &sdkMirror{span: span, scope: scope}
}

// sdkMirrorAdopt decides whether the SDK span that state copies joins its
// test's trace, when the compiled SDK supports it. A root SDK span under a
// test joins it; a child joins when its SDK parent joined the same test's
// trace, whose ID it inherits. The copy then takes the SDK span's ID, so that
// the parent IDs that services receive name copies. It returns the test's
// trace ID, which a root takes.
//
//go:linkname sdkMirrorAdopt
func sdkMirrorAdopt(state, parent any, spanID uint64, root bool) ([16]byte, bool) {
	mirror, ok := state.(*sdkMirror)
	if !ok || apmSpansEnabled.Load() {
		return [16]byte{}, false
	}
	if !root {
		previous, _ := parent.(*sdkMirror)
		if previous == nil || !previous.adopted || previous.scope != mirror.scope {
			return [16]byte{}, false
		}
	}
	s := mirror.span
	s.identity.SpanID = spanID
	s.event.Content.SpanID = spanID
	mirror.adopted = true
	return s.identity.TraceID, true
}

// sdkMirrorAdopted reports whether the SDK must not deliver the span whose
// state this is: its copy reports it.
//
//go:linkname sdkMirrorAdopted
func sdkMirrorAdopted(state any) bool {
	mirror, ok := state.(*sdkMirror)
	return ok && mirror.adopted
}

// sdkMirrorWithheld explains a finished SDK chunk whose spans the SDK does not
// deliver.
//
//go:linkname sdkMirrorWithheld
func sdkMirrorWithheld(withheld, kept int) {
	if !log.DebugEnabled() {
		return
	}
	log.Debug("ci mini tracer: %d SDK spans not sent to APM: their copies report to Test Optimization (DD_CIVISIBILITY_APM_SPANS_ENABLED=true sends them); %d spans of the chunk sent", withheld, kept)
}

// sdkMirrorContext carries the independent CI identity alongside the original
// SDK context. Detaching an SDK parent resets CI parentage to the owning test.
//
//go:linkname sdkMirrorContext
func sdkMirrorContext(ctx context.Context, state any) context.Context {
	if ctx == nil {
		return ctx
	}
	if mirror, ok := state.(*sdkMirror); ok {
		// ContextWithSpan can move a copied span onto context.Background().
		// Retain its test scope there, while an explicit current test wins.
		if _, present := ctx.Value(sdkTestScopeKey{}).(*sdkTestScope); !present {
			ctx = context.WithValue(ctx, sdkTestScopeKey{}, mirror.scope)
		}
		return propagation.WithContext(ctx, mirror.span.identity)
	}
	if scope, ok := ctx.Value(sdkTestScopeKey{}).(*sdkTestScope); ok {
		return propagation.WithContext(ctx, scope.test.identity)
	}
	return ctx
}

// sdkMirrorCapture receives finalized SDK fields while its span lock is held.
// Every map is detached before returning: the SDK may clear and reuse them as
// soon as its lock is released. Delivery runs after that release.
//
//go:linkname sdkMirrorCapture
func sdkMirrorCapture(state any, name, service, resource, kind string, start, duration int64, failed int32, meta func(func(string, string) bool), metrics map[string]float64, originalTrace [16]byte, originalSpan uint64) any {
	mirror, ok := state.(*sdkMirror)
	if !ok {
		return nil
	}
	s := mirror.span
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.finished {
		return nil
	}
	s.finished = true
	s.event.Content.Name, s.event.Content.Service, s.event.Content.Resource, s.event.Content.Type = name, service, resource, kind
	s.event.Content.Start, s.event.Content.Duration, s.event.Content.Error = start, max(duration, 0), failed
	meta(func(key, value string) bool {
		switch key {
		case "_dd.origin", "_dd.p.tid", "_dd.p.dm", "_dd.parent_id", "runtime-id", "test_session_id", "test_module_id", "test_suite_id":
			// CI identity and runtime metadata belong to Mini.
		default:
			s.setMeta(key, value)
		}
		return true
	})
	if len(metrics) != 0 {
		// An empty set, unlike an absent one, is encoded, as the SDK's filtered
		// map was.
		s.event.Content.Metrics.entrySet = newEntrySet[float64](len(metrics))
	}
	for key, value := range metrics {
		switch key {
		case "_sampling_priority_v1", "_dd.top_level", "_dd.profiling.enabled", "_dd.agent_psr", "_dd.rule_psr", "_dd.limit_psr", "test_session_id", "test_module_id", "test_suite_id":
		default:
			s.event.Content.Metrics.set(key, value)
		}
	}
	if !mirror.adopted {
		// Keep the original APM identity for diagnosis without modifying its trace.
		s.setMeta("apm.trace_id", hex.EncodeToString(originalTrace[:]))
		s.setMeta("apm.span_id", strconv.FormatUint(originalSpan, 10))
	}
	s.event.Content.TraceID = binary.BigEndian.Uint64(s.identity.TraceID[8:])
	// The hierarchy inherited from the test stays off the wire: the citestcycle
	// schema has no hierarchy fields on span events, the SDK's spans carry no
	// such tags, and the trace already ties the copy to its test.
	s.event.Type, s.event.Version = "span", 1
	return &sdkMirrorDelivery{client: s.client, event: &s.event}
}

//go:linkname sdkMirrorDeliver
func sdkMirrorDeliver(state any) {
	if delivery, ok := state.(*sdkMirrorDelivery); ok {
		delivery.client.add(delivery.event)
	}
}
