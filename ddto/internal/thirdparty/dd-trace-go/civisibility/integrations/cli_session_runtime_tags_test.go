// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026 Datadog, Inc.

package integrations

import (
	"testing"

	assert "github.com/DataDog/ddtest/ddto/internal/testassert"
	"github.com/DataDog/ddtest/ddto/internal/thirdparty/dd-trace-go/civisibility/constants"
	"github.com/DataDog/ddtest/ddto/internal/thirdparty/dd-trace-go/civisibility/utils"
)

func TestCLISessionRuntimeTagsKeepOverrides(t *testing.T) {
	utils.ResetCITags()
	t.Cleanup(utils.ResetCITags)
	t.Setenv(constants.CIVisibilityRuntimeTagsEnvironmentVariable, `{"runtime.version":"go1.24.0"}`)

	assert.Equal(t, map[string]string{constants.OSArchitecture: "arm64"}, cliSessionRuntimeTags("go1.26.0", "arm64"))
}

func TestCLISessionRuntimeTagsWithoutOverrides(t *testing.T) {
	utils.ResetCITags()
	t.Cleanup(utils.ResetCITags)

	assert.Equal(t, map[string]string{constants.RuntimeVersion: "go1.26.0", constants.OSArchitecture: "arm64"}, cliSessionRuntimeTags("go1.26.0", "arm64"))
	assert.Equal(t, map[string]string{}, cliSessionRuntimeTags("", ""))
}
