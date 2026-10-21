package classify

import "strings"

// Definition says in a few words when a modifier holds: "rises 32 → 128",
// "matches ...", "none of the others".
func Definition(m *Modifier) string { return definition(m) }

// Lookup resolves "classifier.modifier" to its classifier, group and
// modifier. A bare classifier name resolves with a nil group and modifier.
// ok is false when the name is neither.
func (reg *Registry) Lookup(key string) (c *Classifier, g *Group, m *Modifier, ok bool) {
	if c, ok := reg.Get(key); ok {
		return c, nil, nil, true
	}
	i := strings.LastIndexByte(key, '.')
	if i <= 0 {
		return nil, nil, nil, false
	}
	c, found := reg.Get(key[:i])
	if !found {
		return nil, nil, nil, false
	}
	name := key[i+1:]
	for gi := range c.Groups {
		grp := &c.Groups[gi]
		for mi := range grp.Modifiers {
			if grp.Modifiers[mi].Name == name {
				return c, grp, &grp.Modifiers[mi], true
			}
		}
	}
	// The classifier exists but has no such modifier: report the classifier
	// so a caller can tell a wrong modifier from an unknown name.
	return c, nil, nil, false
}
