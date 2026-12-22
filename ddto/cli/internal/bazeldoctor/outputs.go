package bazeldoctor

import (
	"os"
	"slices"
	"sort"
	"strings"

	"github.com/DataDog/ddtest/ddto/cli/internal/bazelinspect"
	"github.com/DataDog/ddtest/ddto/cli/internal/pyjson"
)

// outputFiles is _OutputFiles.
type outputFiles struct {
	json, msgpack, metadata []string
}

type payloadFacts struct {
	testEvents   int
	emptySession bool
}

// outputs holds the doctor's run cache: each output is listed and decoded
// once, by ddtest's inspection, and each path resolved once.
type outputs struct {
	files    map[string]outputFiles
	facts    map[string]payloadFacts
	metadata map[string]any
	resolved map[string]string
	keys     map[string]string
}

func newOutputs() *outputs {
	return &outputs{files: map[string]outputFiles{}, facts: map[string]payloadFacts{}, metadata: map[string]any{},
		resolved: map[string]string{}, keys: map[string]string{}}
}

// inspect is _inspect_outputs: it lists and decodes the outputs that the run
// has not seen.
func (d *doctor) inspect(dirs []string) {
	var pending []string
	seen := map[string]bool{}
	for _, dir := range dirs {
		if _, done := d.cache.files[dir]; !done && !seen[dir] {
			seen[dir] = true
			pending = append(pending, dir)
		}
	}
	if len(pending) == 0 {
		return
	}
	report := bazelinspect.Inspect(pending, d.workers)
	for i, entry := range report.Outputs {
		dir := pending[i]
		var files outputFiles
		for _, payload := range entry.JSONPayloads {
			file := joinPath(dir, payload.Path)
			files.json = append(files.json, file)
			if payload.Decoded {
				d.cache.facts[file] = payloadFacts{payload.TestEvents, payload.EmptySession}
			}
		}
		for _, name := range entry.MsgpackPayloads {
			files.msgpack = append(files.msgpack, joinPath(dir, name))
		}
		for _, sidecar := range entry.Metadata {
			file := joinPath(dir, sidecar.Path)
			files.metadata = append(files.metadata, file)
			if len(sidecar.Document) > 0 {
				value, err := pyjson.Parse(sidecar.Document)
				if err != nil {
					unsupported("sidecar " + file)
				}
				d.cache.metadata[file] = value
			}
		}
		for _, list := range [][]string{files.json, files.msgpack, files.metadata} {
			sort.Slice(list, func(a, b int) bool { return lessPath(list[a], list[b]) })
		}
		d.cache.files[dir] = files
	}
}

// outputFilesOf is _output_files.
func (d *doctor) outputFilesOf(dir string) outputFiles {
	if _, done := d.cache.files[dir]; !done {
		d.inspect([]string{dir})
	}
	return d.cache.files[dir]
}

// payloadTestFacts is _payload_test_facts. A payload that ddtest could not
// decode fails in Python with its JSON error, which the Python doctor prints.
func (d *doctor) payloadTestFacts(file string) payloadFacts {
	facts, ok := d.cache.facts[file]
	if !ok {
		unsupported("payload that ddtest could not decode: " + file)
	}
	return facts
}

// loadMetadata is _load_metadata.
func (d *doctor) loadMetadata(file string) any {
	if value, ok := d.cache.metadata[file]; ok {
		return value
	}
	value := d.loadJSON(file)
	d.cache.metadata[file] = value
	return value
}

// reportMetadata is _report_metadata: a sidecar that does not load is nil.
func (d *doctor) reportMetadata(file string) any {
	if value, ok := d.cache.metadata[file]; ok {
		return value
	}
	data, err := os.ReadFile(file)
	if err != nil {
		return nil
	}
	return parseDocument(file, data)
}

// resolved is _resolved.
func (d *doctor) resolved(text string) string {
	if value, ok := d.cache.resolved[text]; ok {
		return value
	}
	value := resolvePath(text)
	d.cache.resolved[text] = value
	return value
}

// localOutputKey is _local_test_output_key.
func (d *doctor) localOutputKey(dir string) string {
	if key, ok := d.cache.keys[dir]; ok {
		return key
	}
	key := d.computeLocalOutputKey(dir)
	d.cache.keys[dir] = key
	return key
}

func (d *doctor) computeLocalOutputKey(dir string) string {
	if d.testlogs != "" {
		resolved, root := d.resolved(dir), d.resolved(d.testlogs)
		if relative, ok := relativeTo(resolved, root); ok {
			key, err := bazelinspect.RootRelativeTestOutputKey(localKeyPath(resolved, relative))
			if err != nil {
				unsupported("output key of " + dir)
			}
			return key
		}
	}
	return testOutputKey(dir)
}

// relativeTo is str(PurePosixPath(path).relative_to(root)).
// localKeyPath is _local_key_path: the part of an output under the
// configured testlogs root that its key comes from. The BEP strips a path up
// to its testlogs root, or else up to its last testlogs component, so the
// local key strips the same part, but never above the configured root: a
// package named testlogs keeps its place under a bazel-out root, and both
// keys agree under a custom root such as /copy/testlogs.
func localKeyPath(resolved, relative string) string {
	stripped := bazelinspect.TestlogsRelativePath(strings.ReplaceAll(resolved, `\`, "/"))
	if len(stripped) < len(relative) && strings.HasSuffix(relative, "/"+stripped) {
		return stripped
	}
	return relative
}

func relativeTo(text, root string) (string, bool) {
	x, y := pathParts(text), pathParts(root)
	if len(x) < len(y) {
		return "", false
	}
	for i := range y {
		if x[i] != y[i] {
			return "", false
		}
	}
	if len(x) == len(y) {
		return ".", true
	}
	return strings.Join(x[len(y):], "/"), true
}

// testOutputKey is _bep_test_output_key without an artifact name.
func testOutputKey(value string) string {
	key, err := bazelinspect.BepTestOutputKey(value, "")
	if err != nil {
		unsupported("output key of " + value)
	}
	return key
}

// metadataTargetLabel is _metadata_target_label.
func metadataTargetLabel(document any, fallback string) string {
	if object, ok := document.(*pyjson.Object); ok {
		if target, ok := object.Lookup("bazel.target", nil).(string); ok && target != "" {
			return target
		}
	}
	return fallback
}

// expectedTargetOutputs is _expected_targets_outputs, found with one
// discovery. A label that rootsByLabel names is found under those testlogs
// roots instead of bazel-testlogs, in every root that one of its runs used.
func (d *doctor) expectedTargetOutputs(labels []string, allowMissing bool, rootsByLabel map[string][]string) [][]string {
	type targetRoot struct {
		label int
		root  string
	}
	var pairs []targetRoot
	var found []string
	result := make([][]string, len(labels))
	for i, label := range labels {
		testlogs := rootsByLabel[label]
		if len(testlogs) == 0 {
			if d.testlogs == "" {
				// bazel-testlogs is missing and the BEP names no root for it.
				if !allowMissing {
					d.out.fail("cannot resolve expected target " + label + ": bazel-testlogs directory not found")
				}
				continue
			}
			testlogs = []string{d.testlogs}
		}
		for _, root := range testlogs {
			pairs = append(pairs, targetRoot{i, expectedTargetRoot(root, label)})
			found = append(found, pairs[len(pairs)-1].root)
		}
	}
	discovery := bazelinspect.Discover(bazelinspect.DiscoverRequest{Version: 1, TargetRoots: found}, d.workers)
	// The first root that a label was looked up in, and whether it existed,
	// is what a missing target's message names.
	first := map[int]int{}
	for position, target := range discovery.Targets {
		i := pairs[position].label
		if _, seen := first[i]; !seen {
			first[i] = position
		}
		for _, output := range target.Outputs {
			result[i] = append(result[i], purePath(output))
		}
	}
	if allowMissing {
		return result
	}
	for i := range labels {
		position, looked := first[i]
		if !looked || len(result[i]) > 0 {
			continue
		}
		missingPart := "output root"
		if discovery.Targets[position].Exists {
			missingPart = "test.outputs directory"
		}
		d.out.fail("expected target " + missingPart + " not found for " + labels[i] + ": " + pairs[position].root +
			". Run this exact instrumented test target before running the doctor. Do not list build-only, " +
			"wrapper-only, or analysis-only targets in expected_targets. If tests ran with remote execution or " +
			"remote cache, " + remoteTestOutputDownloadHint)
	}
	return result
}

// presentBepTestOutputSources is _present_bep_test_output_sources: the BEP's
// output sources, keeping only roots that are directories here. A BEP written
// elsewhere, such as in another container, names roots that do not exist on
// this machine; those tests are still found under bazel-testlogs. Roots are
// resolved, so that they compare with resolved discovery roots.
func presentBepTestOutputSources(bepFiles []string) bazelinspect.TestOutputSources {
	present := bazelinspect.TestOutputSources{RootsByLabel: map[string][]string{}, RootsByKey: map[string]string{}, Strategies: map[string]string{}}
	if len(bepFiles) == 0 {
		return present
	}
	sources := bazelinspect.BepTestOutputSources(bepFiles)
	resolvedRoots := map[string]string{}
	resolvedIfPresent := func(root string) string {
		resolved, known := resolvedRoots[root]
		if !known {
			if isDir(root) {
				resolved = resolvePath(root)
			}
			resolvedRoots[root] = resolved
		}
		return resolved
	}
	for label, roots := range sources.RootsByLabel {
		var kept []string
		for _, root := range roots {
			if resolved := resolvedIfPresent(root); resolved != "" && !slices.Contains(kept, resolved) {
				kept = append(kept, resolved)
			}
		}
		if len(kept) > 0 {
			present.RootsByLabel[label] = kept
		}
	}
	for key, root := range sources.RootsByKey {
		if resolved := resolvedIfPresent(root); resolved != "" {
			present.RootsByKey[key] = resolved
		}
	}
	present.Strategies = sources.Strategies
	return present
}

// candidateOutputDirsWithBepRoots is _candidate_output_dirs_with_bep_roots:
// candidate output directories under bazel-testlogs and the BEP's other
// roots. An output whose key the BEP binds to a root is taken only from that
// root, and another root contributes only the outputs bound to it, so a stale
// copy in either place is left out.
func (d *doctor) candidateOutputDirsWithBepRoots(sources bazelinspect.TestOutputSources) []string {
	local := ""
	var dirs []string
	if d.testlogs != "" {
		local = d.resolved(d.testlogs)
		for _, dir := range d.candidateOutputDirs(d.testlogs) {
			if root, bound := sources.RootsByKey[outputKeyUnder(local, d.resolved(dir))]; !bound || root == local {
				dirs = append(dirs, dir)
			}
		}
	}
	others := map[string]bool{}
	for _, root := range sources.RootsByKey {
		if root != local {
			others[root] = true
		}
	}
	for _, root := range sortedKeys(others) {
		for _, dir := range d.candidateOutputDirs(root) {
			if sources.RootsByKey[outputKeyUnder(root, d.resolved(dir))] == root {
				dirs = append(dirs, dir)
			}
		}
	}
	return dirs
}

// boundOutputDirs is _bound_output_dirs: a target that the BEP reports under
// its own roots keeps an output in one of those roots only when one of its
// runs wrote that key there, so a stale copy of another run's output is left
// out. Under the local testlogs root it keeps the outputs whose key no
// present root binds, as the uploader does: their run's root is not on this
// machine, or the BEP named no test.outputs for them. Other targets keep
// every output.
func (d *doctor) boundOutputDirs(label string, dirs []string, sources bazelinspect.TestOutputSources) []string {
	roots := sources.RootsByLabel[label]
	if len(roots) == 0 {
		return dirs
	}
	local := ""
	if d.testlogs != "" {
		local = d.resolved(d.testlogs)
	}
	var bound []string
	for _, dir := range dirs {
		resolved := d.resolved(dir)
		// The most specific root decides: a BEP root can sit under TESTLOGS_DIR.
		root := ""
		for _, candidate := range roots {
			if candidate != local && outputKeyUnder(candidate, resolved) != "" {
				root = candidate
				break
			}
		}
		switch {
		case root != "":
			if sources.RootsByKey[outputKeyUnder(root, resolved)] == root {
				bound = append(bound, dir)
			}
		case local != "":
			if key := outputKeyUnder(local, resolved); key != "" {
				if bep, found := sources.RootsByKey[key]; !found || bep == local {
					bound = append(bound, dir)
				}
			}
		}
	}
	return bound
}

// outputKeyUnder is _output_key_under.
func outputKeyUnder(root, dir string) string {
	relative, ok := relativeTo(dir, root)
	if !ok {
		return ""
	}
	return bazelinspect.CanonicalOutputDirectoryKey(relative)
}

// candidateOutputDirs is _discover_candidate_output_dirs.
func (d *doctor) candidateOutputDirs(testlogs string) []string {
	var dirs []string
	for _, output := range bazelinspect.FindTestOutputDirectories(testlogs, 0, d.workers, false) {
		dirs = append(dirs, purePath(output))
	}
	d.inspect(dirs)
	var candidates []string
	for _, dir := range dirs {
		files := d.outputFilesOf(dir)
		if len(files.json) > 0 || len(files.msgpack) > 0 || len(files.metadata) > 0 {
			candidates = append(candidates, dir)
		}
	}
	return candidates
}

const remoteTestOutputDownloadHint = "rerun them with --remote_download_minimal " +
	"--remote_download_regex=.*test[.]outputs.* so Bazel downloads test.outputs locally. " +
	"If the test run also uses --zip_undeclared_test_outputs, rerun the doctor/uploader " +
	"with --artifact-source=bep so local outputs.zip carriers are materialized before discovery."
