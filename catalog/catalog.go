// Package catalog embeds the built-in data shipped with ZevRoute: dialects
// (catalog/dialects/*.yaml, one dialect per file, named after the file).
// A release may define its own dialects or override these by name.
package catalog

import (
	"embed"
	"io/fs"
	"path"
	"sort"
	"strings"
)

//go:embed dialects/*.yaml
var dialects embed.FS

// Dialects returns the built-in dialect documents by name.
func Dialects() map[string][]byte {
	out := map[string][]byte{}
	entries, _ := fs.ReadDir(dialects, "dialects")
	for _, e := range entries {
		data, err := dialects.ReadFile(path.Join("dialects", e.Name()))
		if err != nil {
			continue
		}
		out[strings.TrimSuffix(e.Name(), ".yaml")] = data
	}
	return out
}

// DialectNames lists the built-in dialects.
func DialectNames() []string {
	var names []string
	for n := range Dialects() {
		names = append(names, n)
	}
	sort.Strings(names)
	return names
}
