// Package ash embeds the rule, classifier and cluster packs so that the ashx
// binary works without the features/, classifiers/, clusters/ and actions/
// directories next to it. Use -rules, -classifiers, -clusters and -actions to
// load directories instead, which is how you iterate without rebuilding.
package ash

import (
	"embed"
	"io/fs"
)

//go:embed features/*.json
var embeddedFeatures embed.FS

//go:embed classifiers/*.json
var embeddedClassifiers embed.FS

//go:embed clusters/*.json
var embeddedClusters embed.FS

//go:embed actions/*.json
var embeddedActions embed.FS

// RulesFS returns the embedded features/ directory: the stage #1 rule packs.
func RulesFS() fs.FS { return sub(embeddedFeatures, "features") }

// ClassifiersFS returns the embedded classifiers/ directory: the stage #2
// classifier packs.
func ClassifiersFS() fs.FS { return sub(embeddedClassifiers, "classifiers") }

// ClustersFS returns the embedded clusters/ directory: the stage #3 cluster
// packs.
func ClustersFS() fs.FS { return sub(embeddedClusters, "clusters") }

// ActionsFS returns the embedded actions/ directory: the obvious-action packs.
func ActionsFS() fs.FS { return sub(embeddedActions, "actions") }

func sub(f embed.FS, dir string) fs.FS {
	s, err := fs.Sub(f, dir)
	if err != nil {
		panic(err)
	}
	return s
}
