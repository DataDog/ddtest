// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026 Datadog, Inc.

package utils

import (
	"net"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"runtime/debug"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/DataDog/ddtest/ddto/internal/thirdparty/dd-trace-go/bazel"
	"github.com/DataDog/ddtest/ddto/internal/thirdparty/dd-trace-go/civisibility/constants"
)

// SourceFilePath contains the source path variants CI Visibility needs for one runtime source file.
type SourceFilePath struct {
	// RuntimePath is the raw path returned by runtime.Func.FileLine.
	RuntimePath string
	// FilesystemPath is the best-effort local filesystem path used for source parsing.
	FilesystemPath string
	// RelativePath is the slash-normalized repository path used for tags, CODEOWNERS, and impacted tests.
	RelativePath string
	// FilesystemKnown is true when FilesystemPath is derived from a trusted filesystem or workspace path.
	FilesystemKnown bool
}

// ResolveSourceFilePathFromCITags resolves a runtime source path into tag and filesystem forms.
func ResolveSourceFilePathFromCITags(sourcePath string) SourceFilePath {
	modulePath, moduleDir := "", ""
	if sourcePath != "" && !filepath.IsAbs(sourcePath) {
		modulePath, moduleDir = sourceModuleInfo()
	}
	return withRunfilesSource(resolveSourceFilePathForModule(sourcePath, GetCITagsReadOnly(), modulePath, moduleDir), bazel.SourceRlocation)
}

// Compiler import paths describe modules, independently of a checkout's remote.
func resolveSourceFilePathForModule(sourcePath string, tags map[string]string, modulePath, moduleDir string) SourceFilePath {
	runtimePath := sourcePath
	if !filepath.IsAbs(sourcePath) && filepath.IsAbs(moduleDir) {
		root := tags[constants.GitCheckoutRoot]
		if root == "" {
			root = tags[constants.CIWorkspacePath]
		}
		_, insideCheckout := relativePathInsideWorkspace(root, moduleDir)
		if root == "" || insideCheckout {
			if relative, ok := trimLogicalPrefix(cleanLogicalSourcePath(sourcePath), modulePath); ok {
				sourcePath = filepath.Join(moduleDir, filepath.FromSlash(relative))
			}
		}
	}
	result := resolveSourceFilePath(sourcePath, tags, modulePath)
	result.RuntimePath = runtimePath
	return result
}

// Capture the package directory before TestMain or a test changes directories.
var sourcePackageDirectory, _ = os.Getwd()

// Module discovery and CLI package lookup happen once, outside per-function work.
var sourceModuleInfo = sync.OnceValues(func() (string, string) {
	if modulePath, moduleDir := discoverSourceModule(sourcePackageDirectory); modulePath != "" {
		return modulePath, canonicalCheckoutPath(moduleDir)
	}
	return buildInfoMainModulePath(), ""
})

func discoverSourceModule(directory string) (modulePath, moduleDir string) {
	if directory == "" {
		return "", ""
	}
	if modulePath, moduleDir, ok := CLITestPackageModule(directory); ok {
		return modulePath, moduleDir
	}
	for directory = filepath.Clean(directory); ; directory = filepath.Dir(directory) {
		data, err := os.ReadFile(filepath.Join(directory, "go.mod"))
		if err == nil {
			for line := range strings.SplitSeq(string(data), "\n") {
				fields := strings.Fields(line)
				if len(fields) >= 2 && fields[0] == "module" {
					modulePath = fields[1]
					if strings.HasPrefix(modulePath, "\"") || strings.HasPrefix(modulePath, "`") {
						modulePath, err = strconv.Unquote(modulePath)
						if err != nil {
							return "", ""
						}
					}
					return modulePath, canonicalCheckoutPath(directory)
				}
			}
			return "", ""
		}
		if !os.IsNotExist(err) || filepath.Dir(directory) == directory {
			return "", ""
		}
	}
}

// resolveSourceFilePath resolves a runtime source path with injectable inputs for deterministic tests.
func resolveSourceFilePath(sourcePath string, tags map[string]string, mainModulePath string) SourceFilePath {
	if sourcePath == "" {
		return SourceFilePath{}
	}

	result := SourceFilePath{
		RuntimePath:     sourcePath,
		FilesystemPath:  sourcePath,
		RelativePath:    sourcePath,
		FilesystemKnown: false,
	}

	workspacePath := tags[constants.GitCheckoutRoot]
	if workspacePath == "" {
		workspacePath = tags[constants.CIWorkspacePath]
	}
	if filepath.IsAbs(sourcePath) {
		cleanedPath := filepath.Clean(sourcePath)
		result.FilesystemPath = cleanedPath
		result.FilesystemKnown = true
		result.RelativePath = filepath.ToSlash(cleanedPath)
		if relPath, ok := relativePathInsideWorkspace(workspacePath, cleanedPath); ok {
			result.RelativePath = sourcePathOfBazelOutput(filepath.ToSlash(relPath))
		}
		return result
	}

	logicalPath := cleanLogicalSourcePath(sourcePath)
	result.RelativePath = logicalPath

	repoPrefix := repositoryPathFromURL(tags[constants.GitRepositoryURL])
	if relativePath, ok := trimLogicalPrefix(logicalPath, repoPrefix); ok {
		relativePath = stripConfirmedSemanticImportVersion(relativePath, repoPrefix, mainModulePath)
		result.RelativePath = relativePath
		if workspacePath != "" {
			result.FilesystemPath = filepath.Join(filepath.Clean(workspacePath), filepath.FromSlash(relativePath))
			result.FilesystemKnown = true
		}
		return result
	}

	if relativePath, ok := trimLogicalPrefix(logicalPath, mainModulePath); ok && mainModulePath != "" && mainModulePath != "command-line-arguments" {
		result.RelativePath = relativePath
		return result
	}

	if isWorkspaceRelativeLogicalPath(logicalPath) {
		result.RelativePath = sourcePathOfBazelOutput(logicalPath)
		if workspacePath != "" {
			result.FilesystemPath = filepath.Join(filepath.Clean(workspacePath), filepath.FromSlash(logicalPath))
			result.FilesystemKnown = true
		}
		return result
	}

	return result
}

// sourcePathOfBazelOutput reports a file Bazel generated as the path of the
// package that generates it, so code owners match it. The configuration segment
// varies, and is "cfg" under output path mapping.
func sourcePathOfBazelOutput(relativePath string) string {
	rest, ok := strings.CutPrefix(relativePath, "bazel-out/")
	if !ok {
		return relativePath
	}
	configuration, output, _ := strings.Cut(rest, "/")
	packagePath, ok := strings.CutPrefix(output, "bin/")
	if configuration == "" || !ok || packagePath == "" {
		return relativePath
	}
	return packagePath
}

// relativePathInsideWorkspace returns a clean relative path only when filePath is inside workspacePath.
func relativePathInsideWorkspace(workspacePath, filePath string) (string, bool) {
	if workspacePath == "" {
		return "", false
	}
	relPath, err := filepath.Rel(filepath.Clean(workspacePath), filepath.Clean(filePath))
	if err != nil || relPath == ".." || strings.HasPrefix(relPath, ".."+string(filepath.Separator)) || filepath.IsAbs(relPath) {
		return "", false
	}
	return relPath, true
}

// cleanLogicalSourcePath normalizes a non-absolute runtime path for logical repository matching.
func cleanLogicalSourcePath(sourcePath string) string {
	logicalPath := strings.ReplaceAll(sourcePath, "\\", "/")
	logicalPath = path.Clean(logicalPath)
	if logicalPath == "." {
		return ""
	}
	return strings.TrimPrefix(logicalPath, "./")
}

// trimLogicalPrefix strips prefix from logicalPath only when the match ends on a path segment boundary.
func trimLogicalPrefix(logicalPath, prefix string) (string, bool) {
	if logicalPath == "" || prefix == "" {
		return "", false
	}
	prefix = strings.Trim(path.Clean(strings.ReplaceAll(prefix, "\\", "/")), "/")
	if prefix == "." || prefix == "" {
		return "", false
	}
	if logicalPath == prefix {
		return "", true
	}
	if suffix, ok := strings.CutPrefix(logicalPath, prefix+"/"); ok {
		return suffix, true
	}
	return "", false
}

// repositoryPathFromURL converts common Git remote URL forms into a Go-import-style host/path prefix.
func repositoryPathFromURL(repositoryURL string) string {
	repositoryURL = strings.TrimSpace(repositoryURL)
	if repositoryURL == "" {
		return ""
	}

	if scpHost, scpPath, ok := parseSCPStyleRepositoryURL(repositoryURL); ok {
		return cleanRepositoryHostPath(scpHost, scpPath)
	}

	parsedURL, err := url.Parse(repositoryURL)
	if err != nil || parsedURL.Host == "" {
		return ""
	}
	host := parsedURL.Hostname()
	if host == "" {
		host = parsedURL.Host
	}
	return cleanRepositoryHostPath(host, parsedURL.EscapedPath())
}

// stripConfirmedSemanticImportVersion removes a build-info-confirmed semantic import suffix from a repo-relative path.
func stripConfirmedSemanticImportVersion(relativePath, repoPrefix, mainModulePath string) string {
	moduleDir, version, ok := semanticImportVersionSuffix(mainModulePath, repoPrefix)
	if !ok {
		return relativePath
	}
	if moduleDir == "" {
		if suffix, ok := strings.CutPrefix(relativePath, version+"/"); ok {
			return suffix
		}
		return relativePath
	}
	versionedModuleDir := moduleDir + "/" + version
	if suffix, ok := trimLogicalPrefix(relativePath, versionedModuleDir); ok {
		if suffix == "" {
			return moduleDir
		}
		return moduleDir + "/" + suffix
	}
	return relativePath
}

// semanticImportVersionSuffix returns the module directory and semantic version suffix inside repoPrefix.
func semanticImportVersionSuffix(modulePath, repoPrefix string) (moduleDir string, version string, ok bool) {
	moduleRelativePath, ok := trimLogicalPrefix(modulePath, repoPrefix)
	if !ok || moduleRelativePath == "" {
		return "", "", false
	}
	lastSlash := strings.LastIndex(moduleRelativePath, "/")
	if lastSlash == -1 {
		version = moduleRelativePath
	} else {
		moduleDir = moduleRelativePath[:lastSlash]
		version = moduleRelativePath[lastSlash+1:]
	}
	if !IsSemanticImportVersionSegment(version) {
		return "", "", false
	}
	return moduleDir, version, true
}

// IsSemanticImportVersionSegment reports whether segment is a Go semantic import version suffix.
func IsSemanticImportVersionSegment(segment string) bool {
	if len(segment) < 2 || segment[0] != 'v' {
		return false
	}
	digits := segment[1:]
	if len(digits) > 1 && digits[0] == '0' {
		return false
	}
	version, err := strconv.Atoi(digits)
	if err != nil || version < 2 {
		return false
	}
	for _, r := range segment[1:] {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

// buildInfoMainModulePath returns the main module path embedded in the current binary, if available.
// Build information cannot change while the process runs, and reading it
// parses the binary's whole dependency list, so it is read once.
var buildInfoMainModulePath = sync.OnceValue(func() string {
	buildInfo, ok := debug.ReadBuildInfo()
	if !ok {
		return ""
	}
	return buildInfo.Main.Path
})

// parseSCPStyleRepositoryURL parses Git scp-like remotes such as git@github.com:org/repo.git.
func parseSCPStyleRepositoryURL(repositoryURL string) (host string, repositoryPath string, ok bool) {
	if strings.Contains(repositoryURL, "://") {
		return "", "", false
	}
	hostPart, repositoryPath, ok := strings.Cut(repositoryURL, ":")
	if !ok {
		return "", "", false
	}
	if atIndex := strings.LastIndex(hostPart, "@"); atIndex != -1 {
		hostPart = hostPart[atIndex+1:]
	}
	if hostPart == "" || repositoryPath == "" {
		return "", "", false
	}
	return hostPart, repositoryPath, true
}

// cleanRepositoryHostPath joins a repository host and path into a stable import-prefix candidate.
func cleanRepositoryHostPath(host, repositoryPath string) string {
	host = strings.ToLower(strings.TrimSpace(host))
	if hostWithoutPort, _, err := net.SplitHostPort(host); err == nil {
		host = hostWithoutPort
	}
	repositoryPath = strings.TrimSpace(repositoryPath)
	if unescapedPath, err := url.PathUnescape(repositoryPath); err == nil {
		repositoryPath = unescapedPath
	}
	repositoryPath = strings.Trim(path.Clean(strings.ReplaceAll(repositoryPath, "\\", "/")), "/")
	repositoryPath = strings.TrimSuffix(repositoryPath, ".git")
	if host == "" || repositoryPath == "" || repositoryPath == "." {
		return ""
	}
	return host + "/" + repositoryPath
}

// isWorkspaceRelativeLogicalPath reports whether logicalPath is safe to resolve from the selected source root.
func isWorkspaceRelativeLogicalPath(logicalPath string) bool {
	if logicalPath == "" || strings.HasPrefix(logicalPath, "../") || logicalPath == ".." {
		return false
	}
	segments := strings.Split(logicalPath, "/")
	if slices.Contains(segments, "..") {
		return false
	}
	if len(segments) >= 3 && strings.ContainsAny(segments[0], ".:@") {
		return false
	}
	return true
}
