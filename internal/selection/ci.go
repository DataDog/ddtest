// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026 Datadog, Inc.

package selection

import (
	"context"
	"fmt"
	"maps"

	"github.com/DataDog/ddtest/internal/framework"
	"github.com/DataDog/ddtest/internal/onboard"
	"github.com/DataDog/ddtest/internal/runmetadata"
	"github.com/DataDog/ddtest/internal/settings"
)

func discoverCI(ctx context.Context, provider, file string) (PythonCICommandCatalog, error) {
	if provider != "gitlab" {
		return PythonCICommandCatalog{}, fmt.Errorf("CI catalog discovery currently supports --ci-provider gitlab")
	}
	if selected := settings.GetPlatform(); selected != "" && selected != "python" {
		return PythonCICommandCatalog{}, fmt.Errorf("CI catalog discovery currently supports Python only")
	}
	if selected := settings.GetFramework(); selected != "" && selected != "pytest" {
		return PythonCICommandCatalog{}, fmt.Errorf("CI catalog discovery currently supports pytest only")
	}
	if settings.GetRuntimeTags() != "" {
		return PythonCICommandCatalog{}, fmt.Errorf("CI catalogs retain declared environments; do not supply host runtime tags")
	}
	checkout, err := repositoryCheckout()
	if err != nil {
		return PythonCICommandCatalog{}, err
	}
	catalog, err := onboard.DiscoverPythonGitLabCatalog(ctx, checkout.SourceRoot, file)
	catalog.RepositoryURL, catalog.SHA = checkout.RepositoryURL, checkout.CommitSha
	for i := range catalog.Jobs {
		for j := range catalog.Jobs[i].Commands {
			if catalog.Jobs[i].Commands[j].Service == "" {
				catalog.Jobs[i].Commands[j].Service = runmetadata.ServiceNameFromRepositoryURL(checkout.RepositoryURL)
			}
		}
	}
	return catalog, err
}

func collectCICommands(ctx context.Context, catalog *PythonCICommandCatalog, plannerEnv map[string]string) error {
	checkout, err := repositoryCheckout()
	if err != nil {
		return err
	}
	for i := range catalog.Jobs {
		job := &catalog.Jobs[i]
		for j := range job.Commands {
			if err := ctx.Err(); err != nil {
				return err
			}
			command := &job.Commands[j]
			if command.Unresolved != "" || len(job.Unresolved) > 0 {
				continue
			}
			variables := maps.Clone(plannerEnv)
			maps.Copy(variables, job.Variables)
			maps.Copy(variables, command.Variables)
			if reason := workerPlanningContextGap(variables, catalog.RepositoryURL, plannerEnv); reason != "" {
				command.Unresolved = reason
				continue
			}
			if reason := suitePlanningPolicy(variables); reason != "" {
				command.Unresolved = reason
				continue
			}
			if command.TestLevel != "suite" {
				command.Unresolved = "command planning supports suite level only"
				continue
			}
			if err := onboard.CollectPythonCICommand(ctx, checkout.SourceRoot, *job, command); err != nil {
				if ctx.Err() != nil {
					return ctx.Err()
				}
				if settings.GetStrictDiscovery() {
					return fmt.Errorf("full discovery failed for %s: %w", command.ID, err)
				}
				command.Unresolved = "full discovery failed: " + err.Error()
				continue
			}
			command.UnskippableFiles = unskippableFiles(framework.NewPytest(nil), command.CandidateTestFiles)
		}
	}
	return ctx.Err()
}
