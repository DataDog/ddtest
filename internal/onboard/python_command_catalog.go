package onboard

import "github.com/DataDog/ddtest/internal/testoptimization"

type PythonCICommandCatalog struct {
	SchemaVersion int           `json:"schema_version"`
	CIProvider    string        `json:"ci_provider,omitempty"`
	Source        string        `json:"source"`
	TestLevel     string        `json:"test_level"`
	RepositoryURL string        `json:"repository_url"`
	SHA           string        `json:"sha"`
	Jobs          []PythonCIJob `json:"jobs"`
	Unresolved    []string      `json:"unresolved,omitempty"`
}
type PythonCIJob struct {
	CICommandJob
	Commands []PythonCICommand `json:"commands"`
}
type PythonCICommand struct {
	DiscoveredTests []testoptimization.Test `json:"discovered_tests,omitempty"`
	PythonCatalogCommand
	Service            string            `json:"service"`
	Env                string            `json:"env"`
	TestLevel          string            `json:"test_level"`
	Configurations     map[string]string `json:"configurations,omitempty"`
	EnvironmentHash    string            `json:"environment_hash"`
	PythonVersion      string            `json:"python_version"`
	Packages           string            `json:"packages"`
	CandidateTestFiles []string          `json:"candidate_test_files"`
	UnskippableFiles   []string          `json:"unskippable_files"`
	Unresolved         string            `json:"unresolved,omitempty"`
}
type PythonCatalogCommand struct {
	ID   string   `json:"id"`
	Argv []string `json:"argv"`
	Cwd  string   `json:"cwd"`
}
