package onboard

const CommandCatalogSchemaVersion = 1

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
