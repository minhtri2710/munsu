package formula

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/minhtri2710/munsu/internal/refusal"
	"github.com/minhtri2710/munsu/internal/store"
	"github.com/minhtri2710/munsu/internal/task"
	"go.yaml.in/yaml/v3"
)

var (
	// ErrExists refuses a new formula whose name is taken.
	ErrExists = errors.New("formula already exists")
	// ErrStale refuses a save over a file that changed or went since it was opened.
	ErrStale = errors.New("formula file changed since it was opened")
	// ErrPlanRan refuses a save over a plan that has its run.
	ErrPlanRan = errors.New("plan already has its run")
)

// LossError refuses a save over a file that holds more than a save writes back, until the loss is
// confirmed.
type LossError struct{ Comments, Aliases bool }

func (e *LossError) Error() string {
	var lost []string
	if e.Comments {
		lost = append(lost, "drops its comments")
	}
	if e.Aliases {
		lost = append(lost, "writes its anchors and aliases out in full")
	}
	return "saving this file " + strings.Join(lost, " and ") + "; confirm that, or edit the file in a text editor"
}

// Save writes d as formula d.Name and returns the digest of the file written. opened is the
// digest of the file the draft was read from, "" for a new formula, and confirmed accepts what a
// LossError names. Nothing is written unless d passes what Load checks and the encoded bytes
// load back as d. Runs keep the steps they froze.
//
// Saves through munsu take turns on a lock of the formulas dir. A text editor does not take it:
// a new formula still never replaces a file, but a write made outside munsu between the digest
// check and the rename of an edit is overwritten. The plan block of the file stays as it is.
func Save(e task.Env, d Definition, opened string, confirmed bool) (string, error) {
	return save(e, d, opened, confirmed, func(old *Plan) bool {
		return old == nil && d.Plan == nil || old != nil && d.Plan != nil && old.same(d.Plan) && old.Goal == d.Plan.Goal
	})
}

// SavePlan is Save of a plan munsu makes, or revises with its id and project kept.
func SavePlan(e task.Env, d Definition, opened string) (string, error) {
	return save(e, d, opened, false, func(old *Plan) bool {
		return d.Plan != nil && (opened == "" || old != nil && old.same(d.Plan))
	})
}

// Shown is d with the agents its steps would start now, if it is a plan.
func (d Definition) Shown(e task.Env) (Definition, error) {
	if d.Plan == nil {
		return d, nil
	}
	p := *d.Plan
	p.Agents = map[string]task.Agents{}
	for _, s := range d.Steps {
		if s.kind() != KindTask {
			continue
		}
		as, err := task.StartOpts{Project: p.Project, Layout: s.Layout, Profile: s.Profile}.StepAgents(e)
		if err != nil {
			return d, fmt.Errorf("step %q: %w", s.ID, err)
		}
		p.Agents[s.ID] = as
	}
	d.Plan = &p
	return d, nil
}

// save writes d if may accepts its plan block over old, that of the file it replaces.
func save(e task.Env, d Definition, opened string, confirmed bool, may func(old *Plan) bool) (string, error) {
	if err := validName(d.Name); err != nil {
		return "", err
	}
	h, d := e.Home, d.canonical()
	file := d.Name + ".yaml"
	path := h.Formulas(file)
	if err := d.validate(d.Name); err != nil {
		return "", fmt.Errorf("%s: %w", path, err)
	}
	d, err := d.Shown(e)
	if err != nil {
		return "", err
	}
	data, err := Encode(d)
	if err != nil {
		return "", err
	}
	if len(data) > maxFile {
		return "", &refusal.Refusal{Why: fmt.Sprintf("formula %q is %d bytes of YAML, over the %d a formula file may hold", d.Name, len(data), maxFile), Step: "shorten its briefs"}
	}
	var back Definition
	if err := store.DecodeYAML(data, &back); err != nil {
		return "", fmt.Errorf("formula %q does not encode to YAML that loads; edit %s in a text editor: %w", d.Name, path, err)
	}
	if !reflect.DeepEqual(back, d) {
		return "", &refusal.Refusal{Why: fmt.Sprintf("formula %q does not load back as it was written", d.Name), Step: "edit " + path + " in a text editor"}
	}

	if err := os.MkdirAll(h.Formulas(), 0o700); err != nil {
		return "", err
	}
	// The dir may be new; its entry is made durable as the file's will be.
	if err := store.SyncDir(h.Root); err != nil {
		return "", err
	}
	if fi, err := os.Lstat(h.Formulas()); err != nil {
		return "", err
	} else if !fi.IsDir() {
		return "", &refusal.Refusal{Why: h.Formulas() + " is not a directory of its own, such as a symbolic link", Step: "edit the file in a text editor", Cause: store.ErrNotRegular}
	}
	lock, err := store.LockDir(h.Formulas())
	if err != nil {
		return "", err
	}
	defer lock.Unlock()
	rt, err := os.OpenRoot(h.Formulas())
	if err != nil {
		return "", err
	}
	defer rt.Close()

	block := &refusal.Refusal{Why: "a save cannot add, change or remove the plan block of formula " + d.Name, Step: "propose a new plan, or save the steps as a formula with no plan block"}
	if opened == "" {
		if _, err := rt.Lstat(file); errors.Is(err, fs.ErrNotExist) {
			if !may(nil) {
				return "", block
			}
			if err := d.ran(h); err != nil {
				return "", err
			}
		}
		err := store.WriteFileExclAt(rt, file, data, 0o600)
		if errors.Is(err, fs.ErrExist) {
			return "", &refusal.Refusal{Why: fmt.Sprintf("formula %q already exists", d.Name), Step: "choose another name, or open it to edit it", Cause: ErrExists}
		}
		if err != nil {
			return "", err
		}
		return digestOf(data), nil
	}
	old, err := store.ReadNoFollowAt(rt, file, maxFile)
	if errors.Is(err, fs.ErrNotExist) {
		return "", &refusal.Refusal{Why: fmt.Sprintf("formula %q was removed since it was opened", d.Name), Step: "save it as a new workflow", Cause: ErrStale}
	}
	if err != nil {
		return "", err
	}
	if digestOf(old) != opened {
		return "", &refusal.Refusal{Why: fmt.Sprintf("formula %q changed since it was opened", d.Name), Step: "open it again and redo the edit", Cause: ErrStale}
	}
	var was Definition
	if err := store.DecodeYAML(old, &was); err != nil {
		return "", err
	}
	if !may(was.Plan) {
		return "", block
	}
	if err := was.ran(h); err != nil {
		return "", err
	}
	if loss := losses(old); loss != nil && !confirmed {
		return "", loss
	}
	fi, err := rt.Lstat(file)
	if err != nil {
		return "", err
	}
	if err := store.WriteFileAt(rt, file, data, fi.Mode().Perm()); err != nil {
		return "", err
	}
	return digestOf(data), nil
}

// ran refuses a save of plan d once the run its id names exists.
func (d Definition) ran(h store.Home) error {
	if d.Plan == nil {
		return nil
	}
	_, err := os.Lstat(h.FormulaRuns(d.Plan.ID, "run.yaml"))
	if err == nil {
		return &refusal.Refusal{Why: fmt.Sprintf("plan %s already has its run %s", d.Name, d.Plan.ID), Step: "propose a new plan for the change", Cause: ErrPlanRan}
	} else if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	return err
}

func digestOf(data []byte) string { return fmt.Sprintf("%x", sha256.Sum256(data)) }

// canonical is d as a load of its encoding reads it: no digest, and nothing empty that the file
// omits. d's own slices stay as they were.
func (d Definition) canonical() Definition {
	d.Digest = ""
	if len(d.Vars) == 0 {
		d.Vars = nil
	}
	d.Steps = slices.Clone(d.Steps)
	for i := range d.Steps {
		if len(d.Steps[i].Needs) == 0 {
			d.Steps[i].Needs = nil
		}
	}
	return d
}

// Encode is d as the YAML Save writes; a draft need not be valid. The free text of a formula, its
// layouts, briefs and variable defaults, is styled here: left to choose, yaml.v3 writes a block
// no parser reads for text that starts with a space, tab or newline.
func Encode(d Definition) ([]byte, error) {
	d = d.canonical()
	// Each text is held back under a key no draft can hold, as the encoder reads its own output.
	nonce := rand.Text()
	texts := map[string]string{}
	var bad error
	hold := func(s string) string {
		if s == "" {
			return ""
		}
		if !utf8.ValidString(s) {
			bad = &refusal.Refusal{Why: fmt.Sprintf("%q is not UTF-8 text", s), Step: "retype it"}
		}
		key := nonce + strconv.Itoa(len(texts))
		texts[key] = s
		return key
	}
	for i := range d.Steps {
		d.Steps[i].Layout, d.Steps[i].Brief = hold(d.Steps[i].Layout), hold(d.Steps[i].Brief)
	}
	if d.Plan != nil {
		p := *d.Plan
		p.Project, p.Goal = hold(p.Project), hold(p.Goal)
		d.Plan = &p
	}
	if d.Vars != nil {
		vars := make(map[string]Variable, len(d.Vars))
		for name, v := range d.Vars {
			if v.Default != nil && *v.Default != "" {
				key := hold(*v.Default)
				v.Default = &key
			}
			vars[name] = v
		}
		d.Vars = vars
	}
	if bad != nil {
		return nil, bad
	}
	var n yaml.Node
	if err := n.Encode(d); err != nil {
		return nil, err
	}
	fill(&n, texts)
	return yaml.Marshal(&n)
}

// fill puts each held text back under n, in a style that reads back as the same text.
func fill(n *yaml.Node, texts map[string]string) {
	if s, ok := texts[n.Value]; ok && n.Kind == yaml.ScalarNode {
		n.Value, n.Tag, n.Style = s, "!!str", 0
		odd := strings.ContainsFunc(s, func(r rune) bool { return r != '\n' && r != '\t' && !unicode.IsPrint(r) })
		switch {
		case odd || strings.ContainsAny(s[:1], " \t\n") || s == "<<":
			n.Style = yaml.DoubleQuotedStyle
		case strings.Contains(s, "\n"):
			n.Style = yaml.LiteralStyle
		}
	}
	for _, c := range n.Content {
		fill(c, texts)
	}
}

// losses is what a save of the file data would drop, nil for nothing.
func losses(data []byte) *LossError {
	docs, ok := documents(data)
	// A '#' starts a comment unless it is part of a value. With every '#' swapped for another
	// character, a file whose '#' are all in values reads the same but for that character, which
	// the parser's own comment fields do not tell for every place a comment can be.
	const mark = "\ue000"
	marked, markedOK := documents(bytes.ReplaceAll(data, []byte("#"), []byte(mark)))
	loss := LossError{Comments: !ok || !markedOK || !slices.EqualFunc(docs, marked, func(a, b *yaml.Node) bool { return sameValues(a, b, mark) })}
	var walk func(*yaml.Node)
	walk = func(n *yaml.Node) {
		loss.Aliases = loss.Aliases || n.Anchor != "" || n.Kind == yaml.AliasNode
		for _, c := range n.Content {
			walk(c)
		}
	}
	for _, doc := range docs {
		walk(doc)
	}
	if loss == (LossError{}) {
		return nil
	}
	return &loss
}

func documents(data []byte) (docs []*yaml.Node, ok bool) {
	dec := yaml.NewDecoder(bytes.NewReader(data))
	for {
		var n yaml.Node
		if err := dec.Decode(&n); err != nil {
			return docs, err == io.EOF
		}
		docs = append(docs, &n)
	}
}

func sameValues(a, b *yaml.Node, mark string) bool {
	return a.Kind == b.Kind && a.Value == strings.ReplaceAll(b.Value, mark, "#") &&
		slices.EqualFunc(a.Content, b.Content, func(x, y *yaml.Node) bool { return sameValues(x, y, mark) })
}
