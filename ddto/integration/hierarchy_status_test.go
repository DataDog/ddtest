package integration

import (
	"fmt"
	"testing"
)

// withSpecHierarchyStatus returns the frozen SDK's events with the test.status
// that the CI spec gives suites and modules, which the SDK sends without one
// and Mini derives: a suite fails if one of its tests failed, and otherwise
// passes if one passed or else skips; a module does the same over its suites.
// A test counts with its final status, which replaces the statuses of its
// earlier executions, or with its own status when it has none, as a benchmark.
// A status that the SDK set stays. Comparisons apply this to the SDK's side
// only, so Mini's derived status is checked against this independent one
// instead of being hidden. Events that change are copied; others are shared.
func withSpecHierarchyStatus(events []map[string]any) []map[string]any {
	type outcome struct {
		status any
		final  bool
	}
	tests := map[string]map[string]outcome{}
	for _, event := range events {
		if event["type"] != "test" {
			continue
		}
		content, _ := event["content"].(map[string]any)
		meta, _ := content["meta"].(map[string]any)
		suite, name := fmt.Sprint(content["test_suite_id"]), fmt.Sprint(meta["test.name"])
		if tests[suite] == nil {
			tests[suite] = map[string]outcome{}
		}
		if final, ok := meta["test.final_status"]; ok {
			tests[suite][name] = outcome{final, true}
		} else if previous, ok := tests[suite][name]; !ok || !previous.final {
			tests[suite][name] = outcome{meta["test.status"], false}
		}
	}
	derive := func(statuses []any) string {
		status := "skip"
		for _, s := range statuses {
			switch {
			case s == "fail":
				return "fail"
			case s == "pass":
				status = "pass"
			}
		}
		return status
	}
	out := make([]map[string]any, len(events))
	copy(out, events)
	withStatus := func(i int, derived func() string) any {
		content, _ := out[i]["content"].(map[string]any)
		meta, _ := content["meta"].(map[string]any)
		if status, ok := meta["test.status"]; ok {
			return status
		}
		status := derived()
		copiedMeta := make(map[string]any, len(meta)+1)
		for key, value := range meta {
			copiedMeta[key] = value
		}
		copiedMeta["test.status"] = status
		copiedContent := make(map[string]any, len(content))
		for key, value := range content {
			copiedContent[key] = value
		}
		copiedContent["meta"] = copiedMeta
		copiedEvent := make(map[string]any, len(out[i]))
		for key, value := range out[i] {
			copiedEvent[key] = value
		}
		copiedEvent["content"] = copiedContent
		out[i] = copiedEvent
		return status
	}
	suites := map[string][]any{}
	for i, event := range out {
		if event["type"] != "test_suite_end" {
			continue
		}
		content, _ := event["content"].(map[string]any)
		suite := fmt.Sprint(content["test_suite_id"])
		status := withStatus(i, func() string {
			var statuses []any
			for _, test := range tests[suite] {
				statuses = append(statuses, test.status)
			}
			return derive(statuses)
		})
		module := fmt.Sprint(content["test_module_id"])
		suites[module] = append(suites[module], status)
	}
	for i, event := range out {
		if event["type"] != "test_module_end" {
			continue
		}
		content, _ := event["content"].(map[string]any)
		module := fmt.Sprint(content["test_module_id"])
		withStatus(i, func() string { return derive(suites[module]) })
	}
	return out
}

func TestWithSpecHierarchyStatus(t *testing.T) {
	event := func(kind string, content map[string]any, meta map[string]any) map[string]any {
		content["meta"] = meta
		return map[string]any{"type": kind, "content": content}
	}
	sdk := []map[string]any{
		event("test", map[string]any{"test_suite_id": 3}, map[string]any{"test.name": "TestFlaky", "test.status": "fail"}),
		event("test", map[string]any{"test_suite_id": 3}, map[string]any{"test.name": "TestFlaky", "test.status": "pass", "test.final_status": "pass"}),
		event("test", map[string]any{"test_suite_id": 4}, map[string]any{"test.name": "BenchmarkFails", "test.status": "fail"}),
		event("test_suite_end", map[string]any{"test_suite_id": 3, "test_module_id": 2}, map[string]any{}),
		event("test_suite_end", map[string]any{"test_suite_id": 4, "test_module_id": 5}, map[string]any{}),
		event("test_suite_end", map[string]any{"test_suite_id": 6, "test_module_id": 2}, map[string]any{"test.status": "skip"}),
		event("test_module_end", map[string]any{"test_module_id": 2}, map[string]any{}),
		event("test_module_end", map[string]any{"test_module_id": 5}, map[string]any{}),
	}
	got := withSpecHierarchyStatus(sdk)
	for i, want := range []any{nil, nil, nil, "pass", "fail", "skip", "pass", "fail"} {
		status := got[i]["content"].(map[string]any)["meta"].(map[string]any)["test.status"]
		if sdk[i]["type"] != "test" && status != want {
			t.Fatalf("event %d %s: test.status=%v, want %v", i, sdk[i]["type"], status, want)
		}
	}
	if _, changed := sdk[3]["content"].(map[string]any)["meta"].(map[string]any)["test.status"]; changed {
		t.Fatal("the SDK's own events changed")
	}
}
