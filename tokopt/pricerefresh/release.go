package main

import (
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

// release.go: "pricerefresh release" bumps the plugin's patch version for a
// price table that only gained models. Installed copies update only when the
// version changes, so new prices need one.

var (
	versionRe  = regexp.MustCompile(`"version": "(\d+)\.(\d+)\.(\d+)"`)
	topEntryRe = regexp.MustCompile(`^# Changelog\r?\n\r?\n## \[(\d+\.\d+\.\d+)\]`)
)

// modelName is a card key as people write it: "opus_5_6" is "Opus 5.6".
func modelName(key string) string {
	family, version, _ := strings.Cut(key, "_")
	name := strings.ToUpper(family[:1]) + family[1:]
	if version != "" {
		name += " " + strings.ReplaceAll(version, "_", ".")
	}
	return name
}

// bumpRelease plans the new contents of the two manifests and the changelog. It
// refuses anything but the plain state right after a release: both manifests and
// the newest changelog entry name one version.
func bumpRelease(files map[string]string, models []string, date string) (string, map[string]string, error) {
	var current, next string
	out := map[string]string{}
	for _, name := range []string{pluginManifest, marketplaceManifest} {
		found := versionRe.FindAllStringSubmatch(files[name], -1)
		if len(found) != 1 {
			return "", nil, fmt.Errorf("%s has %d versions, want 1", name, len(found))
		}
		v := strings.Join(found[0][1:], ".")
		if current != "" && v != current {
			return "", nil, fmt.Errorf("%s is at %s, the other manifest at %s", name, v, current)
		}
		current = v
		patch, err := strconv.Atoi(found[0][3])
		if err != nil {
			return "", nil, err
		}
		next = fmt.Sprintf("%s.%s.%d", found[0][1], found[0][2], patch+1)
		out[name] = strings.Replace(files[name], found[0][0], `"version": "`+next+`"`, 1)
	}
	log := files[changelog]
	if m := topEntryRe.FindStringSubmatch(log); m == nil || m[1] != current {
		return "", nil, fmt.Errorf("the newest %s entry is not %s", changelog, current)
	}
	names := make([]string, len(models))
	for i, k := range models {
		names[i] = modelName(k)
	}
	eol := "\n"
	if strings.Contains(log, "\r\n") {
		eol = "\r\n"
	}
	entry := strings.Join([]string{"## [" + next + "] - " + date, "",
		"- Prices for new Claude models: " + strings.Join(names, ", ") + ".", "", ""}, eol)
	at := strings.Index(log, "## [")
	out[changelog] = log[:at] + entry + log[at:]
	return next, out, nil
}

const (
	pluginManifest      = ".claude-plugin/plugin.json"
	marketplaceManifest = ".claude-plugin/marketplace.json"
	changelog           = "CHANGELOG.md"
)

// runRelease compares the refreshed table with the one before it (--before) and
// writes the version bump under --root. Prints the new version.
func runRelease(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("pricerefresh release", flag.ContinueOnError)
	fs.SetOutput(stderr)
	root := fs.String("root", ".", "the repository root")
	before := fs.String("before", "", "the price table before the refresh")
	if err := fs.Parse(args); err != nil || fs.NArg() > 0 || *before == "" {
		return 2
	}
	fail := func(err error) int {
		fmt.Fprintf(stderr, "ERROR: %v\n", err)
		return 1
	}
	read := func(path string) (document, error) {
		raw, err := os.ReadFile(path)
		if err != nil {
			return document{}, err
		}
		d, _, err := readDocument(raw)
		return d, err
	}
	old, err := read(*before)
	if err != nil {
		return fail(err)
	}
	updated, err := read(filepath.Join(*root, defaultPrices))
	if err != nil {
		return fail(err)
	}
	var models []string
	for _, key := range updated.anthropic.keys {
		if _, had := old.anthropic.cards[key]; !had {
			models = append(models, key)
		}
	}
	if models == nil {
		return fail(fmt.Errorf("no new model to release"))
	}
	files := map[string]string{}
	for _, name := range []string{pluginManifest, marketplaceManifest, changelog} {
		raw, err := os.ReadFile(filepath.Join(*root, name))
		if err != nil {
			return fail(err)
		}
		files[name] = string(raw)
	}
	version, planned, err := bumpRelease(files, slices.Clone(models), time.Now().UTC().Format("2006-01-02"))
	if err != nil {
		return fail(err)
	}
	for name, text := range planned {
		if err := writeFile(filepath.Join(*root, name), []byte(text)); err != nil {
			return fail(err)
		}
	}
	fmt.Fprintln(stdout, version)
	return 0
}
