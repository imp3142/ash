package main

import (
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"text/tabwriter"

	ash "ash"
	"ash/internal/action"
	"ash/internal/store"
)

// loadActions reads the obvious-action packs, with the same precedence as the
// other layers: -actions, then ./actions, then the packs embedded in the
// binary.
func loadActions(o *options) (*action.Registry, error) {
	reg := action.NewRegistry()
	var fsys fs.FS
	switch {
	case o.actions != "":
		fsys = os.DirFS(o.actions)
		o.actionFrom = o.actions
	case hasPacks("actions"):
		fsys = os.DirFS("actions")
		o.actionFrom = "./actions"
	default:
		fsys = ash.ActionsFS()
		o.actionFrom = "embedded"
	}
	names, err := fs.Glob(fsys, "*.json")
	if err != nil {
		return nil, err
	}
	sort.Strings(names)
	for _, n := range names {
		if strings.HasPrefix(filepath.Base(n), "_") {
			continue
		}
		data, err := fs.ReadFile(fsys, n)
		if err != nil {
			return nil, err
		}
		if err := reg.LoadPack(filepath.Base(n), data); err != nil {
			return nil, err
		}
		o.packs = append(o.packs, store.Pack{Kind: "action", Name: filepath.Base(n), Body: data})
	}
	return reg, nil
}

// cmdActions lists the declared obvious actions.
func cmdActions(o *options) error {
	reg, err := loadActions(o)
	if err != nil {
		return err
	}
	sels, tags := splitList(o.sel), splitList(o.tags)
	var chosen []*action.Action
	for _, a := range reg.All() {
		if o.pack != "" {
			if ok, _ := filepath.Match(o.pack, a.Pack); !ok {
				continue
			}
		}
		if len(tags) > 0 && !matchAnyTag(tags, append([]string{a.Kind}, a.Labels...)) {
			continue
		}
		if len(sels) > 0 && !matchAny(sels, a.Name) {
			continue
		}
		chosen = append(chosen, a)
	}
	if o.format == "json" {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		return enc.Encode(chosen)
	}
	w := tabwriter.NewWriter(os.Stdout, 2, 4, 2, ' ', 0)
	fmt.Fprintln(w, "ACTION\tKIND\tSEVERITY\tLABELS\tTITLE")
	for _, a := range chosen {
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\n", a.Name, kindLabel(a.Kind), a.Severity,
			strings.Join(a.Labels, ","), cell(a.Title))
	}
	if err := w.Flush(); err != nil {
		return err
	}
	fmt.Fprintf(os.Stderr, "\n%d of %d actions from %s\n", len(chosen), reg.Len(), o.actionFrom)
	return nil
}

// kindLabel is how a kind is written for a person.
func kindLabel(k string) string {
	if k == action.RuleOfThumb {
		return "rule of thumb"
	}
	return k
}

func matchAnyTag(want, have []string) bool {
	for _, t := range want {
		for _, h := range have {
			if strings.EqualFold(t, h) {
				return true
			}
		}
	}
	return false
}

// printActions prints the obvious actions that fired. They come before the
// precedents because they do not depend on them: whatever stage #4 decides,
// these are worth doing.
func printActions(fired []*action.Result) {
	if len(fired) == 0 {
		return
	}
	fmt.Print("\nobvious actions (true whatever the diagnosis; no precedent needed):\n\n")
	for i, r := range fired {
		fmt.Printf("%2d. [%s %s] %s\n", i+1, r.Severity, kindLabel(r.Kind), r.Title)
		if len(r.Labels) > 0 {
			fmt.Printf("    labels: %s\n", strings.Join(r.Labels, ", "))
		}
		fmt.Printf("    do:   %s\n", wrapIndent(r.Do, 70, "          "))
		fmt.Printf("    why:  %s\n", wrapIndent(r.Why, 70, "          "))
		if r.Cost != "" {
			fmt.Printf("    cost: %s\n", r.Cost)
		}
		for _, e := range r.Evidence {
			fmt.Printf("    seen: %s = %s\n", e.Ref, e.Value)
		}
		if r.Source != "" {
			fmt.Printf("    source: %s\n", r.Source)
		}
		fmt.Println()
	}
}
