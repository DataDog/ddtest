// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026 Datadog, Inc.

package bazel

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeRunnerEnviron(t *testing.T, entries ...string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "environ")
	if err := os.WriteFile(path, []byte(strings.Join(entries, "\x00")+"\x00"), 0o600); err != nil {
		t.Fatal(err)
	}
	previous := runnerEnvironPath
	runnerEnvironPath = path
	t.Cleanup(func() { runnerEnvironPath = previous })
}

func setTestTarget(t *testing.T, target string) {
	t.Helper()
	previous := testTarget
	testTarget = target
	t.Cleanup(func() { testTarget = previous })
}

func TestContainerTags(t *testing.T) {
	pod := []string{
		"PATH=/bin",
		"POD_NAME=runner-0",
		"POD_NAMESPACE=buildbarn",
		"K8S_CLUSTER_NAME=ci-cluster",
		"DD_EXTERNAL_ENV=it-false,cn-runner,pu-1234",
		"DD_API_KEY=secret",
	}
	for _, tc := range []struct {
		name    string
		enabled string
		target  string
		environ []string
		want    string
	}{
		{"off by default", "", "//pkg:test", pod, ""},
		{"opted in", "true", "//pkg:test", pod,
			"pod_name:runner-0,kube_namespace:buildbarn,kube_cluster_name:ci-cluster,kube_container_name:runner"},
		{"outside Bazel", "true", "", pod, ""},
		{"invalid switch", "yes", "//pkg:test", pod, ""},
		{"without a container name", "1", "//pkg:test", pod[:4],
			"pod_name:runner-0,kube_namespace:buildbarn,kube_cluster_name:ci-cluster"},
		{"without a cluster", "true", "//pkg:test", []string{"POD_NAME=runner-0", "POD_NAMESPACE=buildbarn"}, ""},
		{"a value that would split the tags", "true", "//pkg:test",
			[]string{"POD_NAME=runner-0,evil:1", "POD_NAMESPACE=buildbarn", "K8S_CLUSTER_NAME=ci-cluster"}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(KubernetesPodTagsEnv, tc.enabled)
			setTestTarget(t, tc.target)
			writeRunnerEnviron(t, tc.environ...)
			if got := ContainerTags(); got != tc.want {
				t.Fatalf("ContainerTags() = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestContainerTagsWithoutRunnerEnviron(t *testing.T) {
	t.Setenv(KubernetesPodTagsEnv, "true")
	setTestTarget(t, "//pkg:test")
	previous := runnerEnvironPath
	runnerEnvironPath = filepath.Join(t.TempDir(), "missing")
	t.Cleanup(func() { runnerEnvironPath = previous })
	if got := ContainerTags(); got != "" {
		t.Fatalf("ContainerTags() = %q, want none", got)
	}
}

func TestRunnerEnvironReadsOnlyContainerKeys(t *testing.T) {
	writeRunnerEnviron(t, "POD_NAME=runner-0", "DD_API_KEY=secret", "TOKEN=x")
	got := runnerEnviron()
	if len(got) != 1 || got["POD_NAME"] != "runner-0" {
		t.Fatalf("runnerEnviron() = %v, want only POD_NAME", got)
	}
}
