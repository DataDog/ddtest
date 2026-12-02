package framework

import "context"

// PlatformEnvironment prepares runtime environments and checks platform prerequisites for frameworks.
// Implementations live in package platform; this consumer interface avoids an import cycle.
type PlatformEnvironment interface {
	Name() string
	SanityCheck(context.Context) error
	// RunEnv prepares execution; the command layer calls SanityCheck before running.
	RunEnv(RuntimeOptions) (map[string]string, error)
	// DiscoveryEnv validates any tracer prerequisite before preparing discovery.
	DiscoveryEnv(context.Context, DiscoveryKind, RuntimeOptions) (map[string]string, error)
}

// RuntimeOptions describes the framework's environment and additional startup files.
// Env overrides inherited values, including explicitly empty values. Methods return
// a fresh map and never modify Env. PreloadFiles are appended after project loaders.
type RuntimeOptions struct {
	// Command supplies the invocation for discovery prerequisite checks.
	Command []string
	// ESM requests ESM instrumentation for execution and its removal for discovery.
	ESM          bool
	Env          map[string]string
	PreloadFiles []string
}

// DiscoveryKind distinguishes file discovery from full test discovery.
type DiscoveryKind uint8

const (
	FileDiscovery DiscoveryKind = iota
	FullDiscovery
)
