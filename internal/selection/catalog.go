package selection

import "github.com/DataDog/ddtest/internal/testoptimization"

// CICommandJob retains the commands declared by one concrete CI job.
type CICommandJob struct {
	Name         string            `json:"name"`
	Stage        string            `json:"stage,omitempty"`
	Image        string            `json:"image,omitempty"`
	Variables    map[string]string `json:"variables,omitempty"`
	BeforeScript []string          `json:"before_script,omitempty"`
	Script       []string          `json:"script,omitempty"`
	AfterScript  []string          `json:"after_script,omitempty"`
	Unresolved   []string          `json:"unresolved,omitempty"`
}

type CatalogJob struct {
	CICommandJob
	Commands []CatalogCommand `json:"commands"`
}
type CatalogCommand struct {
	DiscoveredTests []testoptimization.Test `json:"discovered_tests,omitempty"`
	CommandInvocation
	Framework          string            `json:"framework"`
	Service            string            `json:"service"`
	Env                string            `json:"env"`
	TestLevel          string            `json:"test_level"`
	Configurations     map[string]string `json:"configurations,omitempty"`
	EnvironmentHash    string            `json:"environment_hash"`
	RuntimeVersion     string            `json:"runtime_version"`
	Packages           string            `json:"packages"`
	CandidateTestFiles []string          `json:"candidate_test_files"`
	UnskippableFiles   []string          `json:"unskippable_files"`
	Unresolved         string            `json:"unresolved,omitempty"`
}
type CommandInvocation struct {
	ID   string   `json:"id"`
	Argv []string `json:"argv"`
	Cwd  string   `json:"cwd"`
}
