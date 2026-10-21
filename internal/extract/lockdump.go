package extract

import (
	"ash/internal/feature"
	"ash/internal/lockdump"
)

// lockDump reads the InnoDB transaction and lock dumps in the files a glob
// matches (see package lockdump), once per glob.
func (e *Engine) lockDump(glob string) *lockdump.Dump {
	if d, ok := e.dumps[glob]; ok {
		return d
	}
	var ds []*lockdump.Dump
	for _, f := range e.C.Match(glob) {
		lines, err := f.Lines()
		if err != nil {
			continue
		}
		ds = append(ds, lockdump.Parse(f.Rel, lines))
	}
	d := &lockdump.Dump{}
	if len(ds) > 0 {
		d = lockdump.Merge(ds)
	}
	if e.dumps == nil {
		e.dumps = map[string]*lockdump.Dump{}
	}
	e.dumps[glob] = d
	return d
}

// lockDumpValue reads one measure of the dumps. A file with no dump in it is
// a definite zero: the log was read and held no lock wait.
func (e *Engine) lockDumpValue(r *feature.Rule, s *feature.Source) *feature.Value {
	if _, ok := lockdump.Keys[s.Key]; !ok {
		return missing(r, "", "the lock-dump reader has no measure "+s.Key)
	}
	files := e.C.Match(s.File)
	if len(files) == 0 {
		return missing(r, "", "no file matches "+s.File)
	}
	m := e.lockDump(s.File).Measures()[s.Key]
	v := &feature.Value{Name: r.Name, Type: r.Type, Unit: r.Unit, Source: files[0].Rel}
	switch r.Type {
	case feature.TypeBool:
		v.Bool = m.Value > 0
	default:
		v.Num = m.Value
		v.Type = feature.TypeNumeric
	}
	return v
}
