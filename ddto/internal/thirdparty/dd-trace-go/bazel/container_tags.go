// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026 Datadog, Inc.

package bazel

import (
	"bytes"
	"os"
	"strings"

	"github.com/DataDog/ddtest/ddto/internal/thirdparty/dd-trace-go/env"
)

// KubernetesPodTagsEnv turns on ContainerTags. It is off by default: it reads
// the environment of the container's first process, which only a remote
// executor that runs tests in its own pod, such as Buildbarn, needs.
const KubernetesPodTagsEnv = "DD_TEST_OPTIMIZATION_KUBERNETES_POD_TAGS"

// runnerEnvironPath is the environment of the container's first process.
// Remote executors such as Buildbarn start each test with a clean environment,
// but the runner that spawns it keeps the pod identity Kubernetes gave it.
var runnerEnvironPath = "/proc/1/environ"

// ContainerTags returns the value of _dd.tags.container for the Kubernetes pod
// that runs this Bazel test, so its Infrastructure section can show the pod.
// It returns "" unless KubernetesPodTagsEnv is true, the process runs a Bazel
// test, and the runner's environment names the pod, its namespace and its
// cluster.
func ContainerTags() string {
	if TestTarget() == "" || !parseBoolEnv(env.Get(KubernetesPodTagsEnv)) {
		return ""
	}
	return containerTags(runnerEnviron())
}

// runnerEnviron reads only the keys that container tags need: the rest of the
// runner's environment can hold credentials.
func runnerEnviron() map[string]string {
	data, err := os.ReadFile(runnerEnvironPath)
	if err != nil {
		return nil
	}
	keep := map[string]bool{"POD_NAME": true, "POD_NAMESPACE": true, "K8S_CLUSTER_NAME": true, "DD_EXTERNAL_ENV": true}
	values := make(map[string]string, len(keep))
	for _, entry := range bytes.Split(data, []byte{0}) {
		key, value, ok := strings.Cut(string(entry), "=")
		if ok && keep[key] {
			values[key] = value
		}
	}
	return values
}

// containerTags needs the pod name, namespace and cluster together: anything
// less returns "". The Datadog admission controller sets DD_EXTERNAL_ENV to
// "it-<bool>,cn-<container>,pu-<pod uid>", which adds the container name.
func containerTags(environ map[string]string) string {
	tags := make([]string, 0, 4)
	for _, pair := range [][2]string{
		{"pod_name", environ["POD_NAME"]},
		{"kube_namespace", environ["POD_NAMESPACE"]},
		{"kube_cluster_name", environ["K8S_CLUSTER_NAME"]},
	} {
		if !isTagValue(pair[1]) {
			return ""
		}
		tags = append(tags, pair[0]+":"+pair[1])
	}
	for _, field := range strings.Split(environ["DD_EXTERNAL_ENV"], ",") {
		if name, ok := strings.CutPrefix(field, "cn-"); ok && isTagValue(name) {
			tags = append(tags, "kube_container_name:"+name)
			break
		}
	}
	return strings.Join(tags, ",")
}

func isTagValue(value string) bool {
	return value != "" && !strings.ContainsAny(value, ", \t\n")
}
