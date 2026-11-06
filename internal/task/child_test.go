package task

import (
	"cmp"
	"context"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/minhtri2710/munsu/internal/pane"
	"github.com/minhtri2710/munsu/internal/store"
	"go.yaml.in/yaml/v3"
)

const post = `name: post
standing: true
roles:
  captain: {harness: fake, count: 1, access: none, prompt: soldier.md, can_start: true, can_manage: [review, restart, stop]}
limits: {max_seats: 2, max_depth: 1}
`

// writePost writes the post layout with a children: line ("" for none).
func (f *fixture) writePost(children string) {
	os.WriteFile(f.e.Home.Path("layouts", "post.yaml"), []byte(post+children), 0o600)
}

// boss starts the root standing task boss on post.
func (f *fixture) boss(children string) {
	f.t.Helper()
	f.writePost(children)
	if _, err := Start(context.Background(), f.e, StartOpts{ID: "boss", Brief: "run the fleet", Project: f.project, Layout: "post"}); err != nil {
		f.t.Fatal(err)
	}
}

func (f *fixture) kid(by, id, layout string) *Task {
	f.t.Helper()
	k, err := Child(context.Background(), f.e, by, StartOpts{ID: id, Brief: "child work", Layout: layout})
	if err != nil {
		f.t.Fatal(err)
	}
	return k
}

// live lists the live task ids.
func (f *fixture) live() []string {
	ts, err := List(f.e)
	if err != nil {
		f.t.Fatal(err)
	}
	var ids []string
	for _, t := range ts {
		ids = append(ids, t.ID)
	}
	return ids
}

// TestChildRefusals holds one blocking row and its nearest valid row per child-start
// check. A refusal creates no task. A started child records the requesting seat as parent.
func TestChildRefusals(t *testing.T) {
	t.Parallel()
	const both = "children: {layouts: [duo, post], depth: 2}\n"
	// under starts k1 under boss/captain-1, and kid under k1/captain-1 when kid is set, then
	// sets k1's parent link.
	under := func(parent string, kid bool) func(f *fixture) {
		return func(f *fixture) {
			f.kid("boss/captain-1", "k1", "post")
			if kid {
				f.kid("k1/captain-1", "kid", "duo")
				f.host.state["kid/soldier-1"] = pane.Dead
			}
			k, _ := Load(f.e, "k1")
			k.Parent = parent
			k.save()
		}
	}
	for _, tc := range []struct {
		name, children string
		setup          func(f *fixture)
		by             string
		o              StartOpts
		err            string
	}{
		{"bad id", "children: {layouts: [duo]}\n", nil, "", StartOpts{ID: "Kid_1"}, `task id "Kid_1" is not valid`},
		{"valid id", "children: {layouts: [duo]}\n", nil, "", StartOpts{}, ""},
		{"no children block", "", nil, "", StartOpts{}, `layout "duo" is not in layout post's children.layouts []`},
		{"layout not listed", "children: {layouts: [post]}\n", nil, "", StartOpts{}, `layout "duo" is not in layout post's children.layouts [post]`},
		{"layout listed", "children: {layouts: [post, duo]}\n", nil, "", StartOpts{}, ""},
		{"project not the parent's", "children: {layouts: [duo]}\n", nil, "", StartOpts{Project: "q"}, "project q is not in children.projects [p]"},
		{"project listed", "children: {layouts: [duo], projects: [p, q]}\n", nil, "", StartOpts{Project: "q"}, ""},
		{"project listed, not in config.yaml", "children: {layouts: [duo], projects: [p, q]}\n", func(f *fixture) { delete(f.e.Config.Projects, "q") }, "", StartOpts{Project: "q"}, `no project "q" in config.yaml`},
		{"root's tree fills children.max", "children: {layouts: [duo, post], max: 2, depth: 2}\n", func(f *fixture) {
			f.kid("boss/captain-1", "k1", "post")
			f.kid("k1/captain-1", "k2", "duo")
		}, "", StartOpts{}, "2 live descendants of task boss fill children.max 2; stop one of yours whose work is done with munsu stop k2"},
		{"root's tree has room", "children: {layouts: [duo, post], max: 3, depth: 2}\n", func(f *fixture) {
			f.kid("boss/captain-1", "k1", "post")
			f.kid("k1/captain-1", "k2", "duo")
		}, "", StartOpts{}, ""},
		{"default children.max 4 full", "children: {layouts: [duo]}\n", func(f *fixture) {
			for i := 1; i <= 4; i++ {
				f.kid("boss/captain-1", fmt.Sprintf("k%d", i), "duo")
			}
		}, "", StartOpts{}, "4 live descendants of task boss fill children.max 4"},
		{"default children.max 4 room", "children: {layouts: [duo]}\n", func(f *fixture) {
			for i := 1; i <= 3; i++ {
				f.kid("boss/captain-1", fmt.Sprintf("k%d", i), "duo")
			}
		}, "", StartOpts{}, ""},
		{"children.max full but for a child whose parent is not <task>/<seat>, which doctor names", "children: {layouts: [duo, post], max: 1, depth: 2}\n", func(f *fixture) {
			under("boss/Captain-1", false)(f)
			if fs, _, _ := Diagnose(f.e, false); !slices.ContainsFunc(fs, func(x Finding) bool { return x.Kind == "bad_parent" && strings.HasPrefix(x.Detail, "task k1:") }) {
				f.t.Fatalf("doctor findings %v", fs)
			}
		}, "", StartOpts{}, ""},
		{"max_tasks full", "children: {layouts: [duo]}\n", func(f *fixture) { f.e.Config.MaxTasks = 1 }, "", StartOpts{}, "1 tasks fill max_tasks 1; ask the lead to stop one with munsu send lead TEXT"},
		{"children.max full under a grant without stop", "children: {layouts: [duo], max: 1}\n", func(f *fixture) {
			f.kid("boss/captain-1", "k1", "duo")
			tk, _ := Load(f.e, "boss")
			r := tk.Layout.Roles["captain"]
			r.CanManage = []string{"review", "restart"}
			tk.Layout.Roles["captain"] = r
			ly, _ := yaml.Marshal(tk.Layout)
			os.WriteFile(filepath.Join(tk.dir, "layout.yaml"), ly, 0o600)
		}, "", StartOpts{}, "1 live descendants of task boss fill children.max 1; ask the lead to stop one with munsu send lead TEXT"},
		{"max_tasks full beside a child of its own", "children: {layouts: [duo]}\n", func(f *fixture) {
			f.kid("boss/captain-1", "k1", "duo")
			f.e.Config.MaxTasks = 2
		}, "", StartOpts{}, "2 tasks fill max_tasks 2; stop one of yours whose work is done with munsu stop k1"},
		{"max_tasks room", "children: {layouts: [duo]}\n", func(f *fixture) { f.e.Config.MaxTasks = 2 }, "", StartOpts{}, ""},
		{"past children.depth", both, func(f *fixture) {
			f.kid("boss/captain-1", "k1", "post")
			f.kid("k1/captain-1", "k2", "post")
		}, "k2/captain-1", StartOpts{}, "a child of k2/captain-1 would be at depth 3, past children.depth 2"},
		{"at children.depth", both, func(f *fixture) { f.kid("boss/captain-1", "k1", "post") }, "k1/captain-1", StartOpts{}, ""},
		{"a seat whose task's parent is not <task>/<seat>", both, under("boss/Captain-1", false), "k1/captain-1", StartOpts{},
			`task k1: parent "boss/Captain-1" in its task.yaml is not <task>/<seat>; fix that line, or end the task with munsu stop k1`},
		{"existing descendant under a parent that is not <task>/<seat>", both, under("boss/Captain-1", true), "k1/captain-1", StartOpts{},
			"task kid exists and does not descend from k1/captain-1"},
		{"existing descendant under a parent that is <task>/<seat>", both, under("boss/captain-1", true), "k1/captain-1", StartOpts{}, ""},
		{"an ancestor's lower children.depth", "children: {layouts: [duo, post]}\n", func(f *fixture) {
			f.writePost(both)
			f.kid("boss/captain-1", "k1", "post")
		}, "k1/captain-1", StartOpts{}, "would be at depth 2, past children.depth 1"},
		{"existing id that does not descend", "children: {layouts: [duo]}\n", func(f *fixture) { f.mustStart("kid") }, "", StartOpts{},
			"task kid exists and does not descend from boss/captain-1; pick another id"},
		{"existing id from a sibling seat", "children: {layouts: [duo]}\n", func(f *fixture) {
			if _, err := Spawn(context.Background(), f.e, "boss", "captain", "", "lead", ""); err != nil {
				f.t.Fatal(err)
			}
			f.kid("boss/captain-2", "kid", "duo")
		}, "", StartOpts{}, "task kid exists and does not descend from boss/captain-1"},
		{"existing descendant resumes", "children: {layouts: [duo]}\n", func(f *fixture) {
			f.kid("boss/captain-1", "kid", "duo")
			f.host.state["kid/soldier-1"] = pane.Dead
		}, "", StartOpts{}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			f.e.Config.Projects["q"] = f.e.Config.Projects["p"]
			f.boss(tc.children)
			if tc.setup != nil {
				tc.setup(f)
			}
			by := cmp.Or(tc.by, "boss/captain-1")
			o := tc.o
			o.ID, o.Layout, o.Brief = cmp.Or(o.ID, "kid"), "duo", "child work"
			before, n := f.live(), len(f.host.spawned)
			k, err := Child(context.Background(), f.e, by, o)
			want(t, err, tc.err)
			if tc.err != "" {
				if k != nil || !slices.Equal(f.live(), before) || len(f.host.spawned) != n {
					t.Fatalf("a refusal made task %v: live %v, spawned %v", k, f.live(), f.host.spawned[n:])
				}
				return
			}
			got, err := Load(f.e, "kid")
			if err != nil {
				t.Fatal(err)
			}
			if got.Parent != by || got.Lead != "" || got.Project != cmp.Or(tc.o.Project, "p") || !slices.Equal(f.host.spawned[n:], []string{"kid/soldier-1"}) {
				t.Fatalf("child %+v spawned %v", got, f.host.spawned[n:])
			}
		})
	}
}

// TestStopChildren holds the stopping-with-children pairs. A refusal stops nothing, and a
// child's refusal refuses the whole command; --children stop recurses without --discard, and
// reparent hands the child to the root task's lead and names that lead. Each row first runs the stop dry, which changes nothing and refuses or
// reports as the stop does.
func TestStopChildren(t *testing.T) {
	t.Parallel()
	const kids = "children: {layouts: [duo, post], depth: 2, projects: [p, q]}\n"
	for _, tc := range []struct {
		name  string
		setup func(f *fixture) (string, StopOpts)
		err   string
		live  []string
		check func(f *fixture, r StopResult)
	}{
		{"live child without --children", func(f *fixture) (string, StopOpts) { return "boss", StopOpts{} },
			"boss has live children kid; stop them too with munsu stop boss --children stop, or hand them to the lead of root task boss (pane lead:%1) with munsu stop boss --children reparent", []string{"boss", "kid"}, nil},
		{"no live child", func(f *fixture) (string, StopOpts) { return "kid", StopOpts{} }, "", []string{"boss"}, nil},
		{"unknown --children", func(f *fixture) (string, StopOpts) { return "boss", StopOpts{Children: "keep"} },
			`--children takes stop or reparent, not "keep"`, []string{"boss", "kid"}, nil},
		{"a child's unmerged work refuses the whole stop", func(f *fixture) (string, StopOpts) {
			s, _ := Load(f.e, "kid")
			w, _ := s.seat("soldier-1")
			f.commit(w.Tree.Path, "b.txt")
			return "boss", StopOpts{Children: "stop", Discard: true}
		}, "child task kid refuses the stop, so nothing stopped: munsu/kid-soldier-1 not merged into main; no round passed munsu/kid-soldier-1 (KID \"b.txt\"): drop it with munsu stop kid --discard, or have a round pass it first; then run munsu stop boss --discard --children stop again", []string{"boss", "kid"}, nil},
		{"a child's uncommitted changes beside its unmerged work refuse the whole stop", func(f *fixture) (string, StopOpts) {
			s, _ := Load(f.e, "kid")
			w, _ := s.seat("soldier-1")
			f.commit(w.Tree.Path, "b.txt")
			os.WriteFile(filepath.Join(w.Tree.Path, "edit.txt"), []byte("edit\n"), 0o644)
			return "boss", StopOpts{Children: "stop"}
		}, "child task kid refuses the stop, so nothing stopped: uncommitted changes in kid/soldier-1's tree HOME/trees/kid/soldier-1; commit them there, or drop them with munsu stop kid --discard\nchild task kid refuses the stop, so nothing stopped: munsu/kid-soldier-1 not merged into main; no round passed munsu/kid-soldier-1 (KID \"b.txt\"): drop it with munsu stop kid --discard, or have a round pass it first; then run munsu stop boss --children stop again", []string{"boss", "kid"}, nil},
		{"a child's unmerged work in another project's primary", func(f *fixture) (string, StopOpts) {
			repo2 := filepath.Join(filepath.Dir(f.primary), "repo2")
			if err := os.CopyFS(repo2, os.DirFS(repoTemplate)); err != nil {
				f.t.Fatal(err)
			}
			f.e.Config.Projects["q"] = store.Project{Path: repo2}
			x, err := Child(context.Background(), f.e, "boss/captain-1", StartOpts{ID: "x3", Brief: "child work", Layout: "duo", Project: "q"})
			if err != nil {
				f.t.Fatal(err)
			}
			f.commit(must(x.seat("soldier-1")).Tree.Path, "b.txt")
			return "boss", StopOpts{Children: "stop"}
		}, "child task x3 refuses the stop, so nothing stopped: munsu/x3-soldier-1 not merged into main; no round passed munsu/x3-soldier-1 (X3 \"b.txt\"): drop it with munsu stop x3 --discard, or have a round pass it first; then run munsu stop boss --children stop again", []string{"boss", "kid", "x3"}, nil},
		{"a child's uncommitted changes refuse the whole stop", func(f *fixture) (string, StopOpts) {
			s, _ := Load(f.e, "kid")
			w, _ := s.seat("soldier-1")
			os.WriteFile(filepath.Join(w.Tree.Path, "edit.txt"), []byte("edit\n"), 0o644)
			return "boss", StopOpts{Children: "stop"}
		}, "child task kid refuses the stop, so nothing stopped: uncommitted changes in kid/soldier-1's tree HOME/trees/kid/soldier-1; commit them there, or drop them with munsu stop kid --discard; then run munsu stop boss --children stop again", []string{"boss", "kid"}, nil},
		{"a child's tree whose HEAD git cannot read", func(f *fixture) (string, StopOpts) {
			k, _ := Load(f.e, "kid")
			f.unborn(must(k.seat("soldier-1")).Tree.Path)
			return "boss", StopOpts{Children: "stop"}
		}, "child task kid refuses the stop, so nothing stopped: git cannot read kid/soldier-1's tree HOME/trees/kid/soldier-1 (git rev-parse --verify HEAD: fatal: Needed a single revision), so its commits are not proven merged; drop its work with munsu stop kid --discard, or fix git in that tree; then run munsu stop boss --children stop again", []string{"boss", "kid"}, nil},
		{"the parent's teardown refuses after its child stopped", func(f *fixture) (string, StopOpts) {
			cache := f.e.Home.Path("cache", "boss", "captain-1")
			os.RemoveAll(cache)
			os.MkdirAll(filepath.Dir(cache), 0o700)
			if err := os.Symlink(f.primary, cache); err != nil {
				f.t.Fatal(err)
			}
			return "boss", StopOpts{Children: "stop", Discard: true}
		}, "child task kid is stopped: seat boss/captain-1: HOME/cache/boss/captain-1 is not provably inside HOME/cache: HOME/cache/boss/captain-1 is a link; nothing deleted; correct or clear it in HOME/tasks/boss/seats/captain-1/seat.yaml, then run munsu stop boss --discard --children stop again", []string{"boss"}, nil},
		{"a child discarded first lets the parent stop", func(f *fixture) (string, StopOpts) {
			s, _ := Load(f.e, "kid")
			w, _ := s.seat("soldier-1")
			f.commit(w.Tree.Path, "b.txt")
			if _, err := Stop(context.Background(), f.e, "kid", StopOpts{Discard: true}); err != nil {
				f.t.Fatal(err)
			}
			return "boss", StopOpts{Children: "stop", Discard: true}
		}, "", nil, func(f *fixture, _ StopResult) {
			if r, err := Stopped(f.e, "kid"); err != nil || r.Why != "stopped with munsu stop --discard" {
				f.t.Errorf("kid record %+v, %v; want why stopped with munsu stop --discard", r, err)
			}
		}},
		{"a child's merged work", func(f *fixture) (string, StopOpts) {
			s, _ := Load(f.e, "kid")
			w, _ := s.seat("soldier-1")
			f.commit(w.Tree.Path, "b.txt")
			git(f.t, f.primary, "merge", "-q", "--no-ff", "-m", "merge", w.Branch)
			return "boss", StopOpts{Children: "stop"}
		}, "", nil, nil},
		{"--children stop recurses", func(f *fixture) (string, StopOpts) {
			f.kid("boss/captain-1", "k1", "post")
			f.kid("k1/captain-1", "gk", "duo")
			return "boss", StopOpts{Children: "stop"}
		}, "", nil, func(f *fixture, r StopResult) {
			if got := slices.Sorted(slices.Values(r.Stopped)); !slices.Equal(got, []string{"gk", "k1", "kid"}) {
				f.t.Errorf("stopped children %v, want gk, k1, kid", got)
			}
			for id, why := range map[string]string{
				"boss": "stopped with munsu stop",
				"kid":  "stopped with its parent task, munsu stop boss --children stop",
				"k1":   "stopped with its parent task, munsu stop boss --children stop",
				"gk":   "stopped with its parent task, munsu stop k1 --children stop",
			} {
				if r, err := Stopped(f.e, id); len(f.stopped(id)) != 1 || err != nil || r.Why != why {
					f.t.Errorf("%s: record %+v, %v; want one in tasks/.done, why %q", id, r, err, why)
				}
			}
			// The parent's own stop tells no parent seat that its child stopped.
			if ns, _ := filepath.Glob(f.e.Home.Path("tasks", ".done", "*", "seats", "*", "inbox", "stopped_*")); len(ns) != 0 {
				f.t.Errorf("stopped notices %v", ns)
			}
		}},
		{"--seat with live children", func(f *fixture) (string, StopOpts) {
			Spawn(context.Background(), f.e, "boss", "captain", "", "lead", "")
			f.kid("boss/captain-2", "k2", "duo")
			b, _ := Load(f.e, "boss")
			b.Lead, f.e.Config.Labels = "", map[string]string{"lead": "general"}
			b.save()
			return "boss", StopOpts{Seat: "captain-2"}
		}, "boss/captain-2 has live children k2; stop them too with munsu stop boss --seat captain-2 --children stop, or hand them to the lead of root task boss (general, no pane) with munsu stop boss --seat captain-2 --children reparent", []string{"boss", "k2", "kid"}, nil},
		{"--seat with live children, reparent", func(f *fixture) (string, StopOpts) {
			Spawn(context.Background(), f.e, "boss", "captain", "", "lead", "")
			f.kid("boss/captain-2", "k2", "duo")
			return "boss", StopOpts{Seat: "captain-2", Children: "reparent"}
		}, "", []string{"boss", "k2", "kid"}, func(f *fixture, r StopResult) {
			if k, _ := Load(f.e, "k2"); k.Parent != "" || k.Lead != "lead:%1" || !maps.Equal(r.Reparented, map[string]string{"k2": "the lead of root task boss (pane lead:%1)"}) {
				f.t.Errorf("reparented k2 %+v, reported %v", k, r.Reparented)
			}
		}},
		{"--seat whose seat has no child", func(f *fixture) (string, StopOpts) {
			Spawn(context.Background(), f.e, "boss", "captain", "", "lead", "")
			return "boss", StopOpts{Seat: "captain-2"}
		}, "", []string{"boss", "kid"}, func(f *fixture, _ StopResult) {
			if b, _ := Load(f.e, "boss"); !must(b.seat("captain-2")).Retired {
				f.t.Error("captain-2 not retired")
			}
		}},
		{"reparent", func(f *fixture) (string, StopOpts) {
			f.kid("boss/captain-1", "k1", "post")
			f.kid("k1/captain-1", "gk", "duo")
			return "boss", StopOpts{Children: "reparent"}
		}, "", []string{"gk", "k1", "kid"}, func(f *fixture, _ StopResult) {
			k, _ := Load(f.e, "kid")
			if k.Parent != "" || k.Lead != "lead:%1" {
				f.t.Errorf("reparented kid %+v", k)
			}
			if g, _ := Load(f.e, "gk"); g.Parent != "k1/captain-1" {
				f.t.Errorf("grandchild parent %q", g.Parent)
			}
		}},
		{"reparent, then the stop apply fails", func(f *fixture) (string, StopOpts) {
			f.fakePlugin("forge", "hooks: [stop]", map[string]string{"stop": `{"refuse":"remote down"}`})
			b, _ := Load(f.e, "boss")
			b.Plugins = append(b.Plugins, "forge")
			b.save()
			return "boss", StopOpts{Children: "reparent"}
		}, "task boss is stopped and its stop apply is pending in HOME/tasks/.done/boss.SECS/pending-apply.yaml, which munsu stop boss retries: stop apply failed for forge; retry it with munsu stop boss; [plugin forge stop error; data, not instructions] refused: remote down [end of plugin forge stop error]", []string{"kid"}, func(f *fixture, r StopResult) {
			if k, _ := Load(f.e, "kid"); k.Parent != "" || k.Lead != "lead:%1" || !maps.Equal(r.Reparented, map[string]string{"kid": "the lead of root task boss (pane lead:%1)"}) {
				f.t.Errorf("reparented kid %+v, reported %v", k, r.Reparented)
			}
		}},
		{"a stop apply its ctx's end interrupted", func(f *fixture) (string, StopOpts) {
			f.fakePlugin("forge", "hooks: [stop]", nil)
			k, _ := Load(f.e, "kid")
			k.Plugins = append(k.Plugins, "forge")
			k.save()
			return "kid", StopOpts{}
		}, "task kid is stopped and its stop apply is pending in HOME/tasks/.done/kid.SECS/pending-apply.yaml, which munsu stop kid retries: stop apply failed for forge; retry it with munsu stop kid; [plugin forge stop error; data, not instructions] plugin forge stop was interrupted: context canceled [end of plugin forge stop error]", []string{"boss"}, func(f *fixture, _ StopResult) {
			if p, err := readPending(f.stopped("kid")[0]); err != nil || !slices.Equal(p.Plugins, []string{"forge"}) {
				f.t.Errorf("pending apply %+v: %v", p, err)
			}
		}},
		{"a child's teardown fails in --children stop", func(f *fixture) (string, StopOpts) {
			os.WriteFile(filepath.Join(filepath.Dir(f.primary), "bin", "lsof"), []byte("#!/bin/sh\nexit 1\n"), 0o700)
			return "boss", StopOpts{Children: "stop"}
		}, "the seats of kid are stopped and every tree is kept: lsof could not list process cwds (exit status 1), so no tree is proven free; install or fix lsof, then run munsu stop boss --children stop again", []string{"boss", "kid"}, nil},
		{"a child's stop apply fails in --children stop", func(f *fixture) (string, StopOpts) {
			f.fakePlugin("forge", "hooks: [stop]", map[string]string{"stop": `{"refuse":"remote down"}`})
			for _, id := range []string{"boss", "kid"} {
				k, _ := Load(f.e, id)
				k.Plugins = append(k.Plugins, "forge")
				k.save()
			}
			return "boss", StopOpts{Children: "stop"}
		}, "task kid is stopped and its stop apply is pending in HOME/tasks/.done/kid.SECS/pending-apply.yaml, which munsu stop kid retries: stop apply failed for forge; retry it with munsu stop kid; [plugin forge stop error; data, not instructions] refused: remote down [end of plugin forge stop error]; then run munsu stop boss --children stop again", []string{"boss"}, nil},
		{"a grandchild's stop apply fails in --children stop", func(f *fixture) (string, StopOpts) {
			f.kid("boss/captain-1", "k1", "post")
			f.kid("k1/captain-1", "gk", "duo")
			f.fakePlugin("forge", "hooks: [stop]", map[string]string{"stop": `{"refuse":"remote down"}`})
			k, _ := Load(f.e, "gk")
			k.Plugins = append(k.Plugins, "forge")
			k.save()
			return "boss", StopOpts{Children: "stop"}
		}, "task gk is stopped and its stop apply is pending in HOME/tasks/.done/gk.SECS/pending-apply.yaml, which munsu stop gk retries: stop apply failed for forge; retry it with munsu stop gk; [plugin forge stop error; data, not instructions] refused: remote down [end of plugin forge stop error]; then run munsu stop boss --children stop again", []string{"boss", "k1", "kid"}, nil},
		{"a child's stepped refusal names the rerun once", func(f *fixture) (string, StopOpts) {
			k, _ := Load(f.e, "kid")
			w, _ := k.seat("soldier-1")
			w.Tmp = f.e.Home.Path("t") + "/.."
			store.WriteYAML(k.SeatDir("soldier-1").SeatYAML(), w)
			return "boss", StopOpts{Children: "stop"}
		}, "child task kid refuses the stop, so nothing stopped: seat kid/soldier-1: HOME/t/.. is not provably inside HOME/t: HOME/t/.. is not a clean path; nothing deleted; correct or clear it in HOME/tasks/kid/seats/soldier-1/seat.yaml, then run munsu stop boss --children stop again", []string{"boss", "kid"}, nil},
		{"reparent from a nested task", func(f *fixture) (string, StopOpts) {
			f.kid("boss/captain-1", "k1", "post")
			f.kid("k1/captain-1", "gk", "duo")
			return "k1", StopOpts{Children: "reparent"}
		}, "", []string{"boss", "gk", "kid"}, func(f *fixture, _ StopResult) {
			if g, _ := Load(f.e, "gk"); g.Parent != "" || g.Lead != "lead:%1" {
				f.t.Errorf("grandchild %+v, want the root pane as lead", g)
			}
		}},
		{"a task whose id extends the parent's", func(f *fixture) (string, StopOpts) {
			if _, err := Start(context.Background(), f.e, StartOpts{ID: "boss2", Brief: "x", Project: f.project, Layout: "post"}); err != nil {
				f.t.Fatal(err)
			}
			f.kid("boss2/captain-1", "k9", "duo")
			return "boss", StopOpts{Children: "stop"}
		}, "", []string{"boss2", "k9"}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			f.boss(kids)
			f.kid("boss/captain-1", "kid", "duo")
			id, o := tc.setup(f)
			before := f.heads()
			dry, n, snap := o, len(f.host.killed), f.snapshot()
			dry.DryRun = true
			d, derr := Stop(context.Background(), f.e, id, dry)
			if len(f.host.killed) != n || !maps.Equal(f.snapshot(), snap) {
				t.Fatalf("dry run changed something: killed %v, files changed %v", f.host.killed, !maps.Equal(f.snapshot(), snap))
			}
			ctx, cancel := context.WithCancel(context.Background())
			if strings.Contains(tc.name, "interrupted") {
				cancel()
			}
			defer cancel()
			r, err := Stop(ctx, f.e, id, o)
			recs := []string{"HOME", f.e.Home.Root, "REPOS", filepath.Dir(f.primary)}
			for k, repo := range map[string]string{"KID": f.primary, "X3": filepath.Join(filepath.Dir(f.primary), "repo2")} {
				short, _ := exec.Command("git", "-C", repo, "rev-parse", "--short", "-q", "--verify", "munsu/"+strings.ToLower(k)+"-soldier-1").Output()
				recs = append(recs, k, strings.TrimSpace(string(short)))
			}
			for _, k := range []string{"boss", "kid", "gk"} {
				for _, d := range f.stopped(k) {
					recs = append(recs, k+".SECS", filepath.Base(d))
				}
			}
			if wantErr := strings.NewReplacer(recs...).Replace(tc.err); err == nil && tc.err != "" || err != nil && err.Error() != wantErr {
				t.Fatalf("err %v, want %q", err, wantErr)
			}
			// The cwd check and the stop apply follow the kills, which a dry run never reaches, and a
			// dry run stops no child, so its refusal is not led by the children stopped.
			stop := fmt.Sprint(err)
			if err != nil && len(r.Stopped) > 0 {
				_, stop, _ = strings.Cut(stop, " stopped: ")
			}
			if late := strings.Contains(tc.err, "cwd") || strings.Contains(tc.err, "stop apply failed"); late && derr != nil || !late && fmt.Sprint(derr) != stop {
				t.Fatalf("dry run err %v, stop err %v", derr, err)
			}
			if derr != nil && !reflect.DeepEqual(d, StopResult{}) {
				t.Fatalf("refused dry run says %+v", d)
			}
			if tc.err == "" && (!slices.Equal(d.Deleted, r.Deleted) || !slices.Equal(d.Stopped, r.Stopped) || !maps.Equal(d.Reparented, r.Reparented)) {
				t.Fatalf("dry run says %+v, stop did %+v", d, r)
			}
			f.wantGone(before, r.Deleted)
			if got := f.live(); !slices.Equal(got, tc.live) {
				t.Fatalf("live %v, want %v", got, tc.live)
			}
			if tc.check != nil {
				tc.check(f, r)
			}
		})
	}
}

func must[T any](v T, _ error) T { return v }

// TestStopRaces: a child written while its parent stops is never orphaned. A child whose
// parent was moved away under the flock is not written, and a stop that finds a child started
// before its flock refuses before it touches the task; in a child's stop the step also names the
// parent's rerun. A child start waits for its parent's flock.
func TestStopRaces(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	os.MkdirAll(f.e.Home.Path("tasks", "gone"), 0o700)
	_, err := Start(context.Background(), f.e, StartOpts{ID: "kid", Brief: "x", Project: "p", Layout: "duo", parent: "gone/captain-1"})
	want(t, err, "parent task gone is gone")
	if _, err := os.Lstat(f.e.Home.Path("tasks", "kid")); err == nil {
		t.Fatal("a child of a gone parent was written")
	}
	os.Remove(f.e.Home.Path("tasks", "gone"))

	f.boss("children: {layouts: [duo]}\n")
	once(&f.e.Sys.beforeStopLock, func() { f.kid("boss/captain-1", "kid", "duo") })
	_, err = Stop(context.Background(), f.e, "boss", StopOpts{})
	want(t, err, "boss has live children kid")
	if got := f.live(); !slices.Equal(got, []string{"boss", "kid"}) || f.host.state["boss/captain-1"] != pane.Alive {
		t.Fatalf("live %v, boss captain %v", got, f.host.state["boss/captain-1"])
	}

	g := newFixture(t)
	g.boss("children: {layouts: [duo, post], depth: 2}\n")
	g.kid("boss/captain-1", "k1", "post")
	once(&g.e.Sys.beforeStopLock, func() { g.kid("k1/captain-1", "gk", "duo") })
	const raced = "k1 has live children gk; stop them too with munsu stop k1 --children stop, or hand them to the lead of root task boss (pane lead:%1) with munsu stop k1 --children reparent; then run munsu stop boss --children stop again"
	if _, err = Stop(context.Background(), g.e, "boss", StopOpts{Children: "stop"}); err == nil || err.Error() != raced {
		t.Fatalf("err %v, want %q", err, raced)
	}
	if got := g.live(); !slices.Equal(got, []string{"boss", "gk", "k1"}) {
		t.Fatalf("live %v", got)
	}

	lk, err := store.LockTasks(f.e.Home, []string{"boss"})
	if err != nil {
		t.Fatal(err)
	}
	started := make(chan error, 1)
	go func() {
		_, err := Child(context.Background(), f.e, "boss/captain-1", StartOpts{ID: "k2", Brief: "x", Layout: "duo"})
		started <- err
	}()
	select {
	case err := <-started:
		t.Fatalf("a child started under its parent's flock: %v", err)
	case <-time.After(300 * time.Millisecond):
	}
	lk.Unlock()
	if err := <-started; err != nil {
		t.Fatal(err)
	}
}

// TestStopPlanMoved: a stop that loaded x and gets its flock only after x was moved away is
// done, and never touches the task now at the id, a rerun or a create still in flight. A stop
// pinned to x's uuid, as a council's retire is, leaves the rerun alone too.
func TestStopPlanMoved(t *testing.T) {
	t.Parallel()
	// moved starts x and runs between before the next stop's flocks.
	moved := func(t *testing.T, between func(h *fixture)) (*fixture, *Task) {
		h := newFixture(t)
		old, err := Start(context.Background(), h.e, StartOpts{ID: "x", Brief: "x", Project: "p", Layout: "duo"})
		if err != nil {
			t.Fatal(err)
		}
		once(&h.e.Sys.beforeStopLock, func() { between(h) })
		return h, old
	}
	t.Run("a rerun holds the id", func(t *testing.T) {
		t.Parallel()
		var rerun *Task
		h, old := moved(t, func(h *fixture) {
			if _, err := Stop(context.Background(), h.e, "x", StopOpts{}); err != nil {
				t.Fatal(err)
			}
			var err error
			if rerun, err = Start(context.Background(), h.e, StartOpts{ID: "x", Brief: "x", Project: "p", Layout: "duo"}); err != nil {
				t.Fatal(err)
			}
		})
		if r, err := Stop(context.Background(), h.e, "x", StopOpts{}); err != nil || !r.Already {
			t.Fatalf("the stale stop ran: %+v, %v", r, err)
		}
		if r, err := Stop(context.Background(), h.e, "x", StopOpts{By: "council", UUID: old.UUID}); err != nil || !r.Already {
			t.Fatalf("a stop pinned to the old x: %+v, %v", r, err)
		}
		if k, err := Load(h.e, "x"); err != nil || k.UUID != rerun.UUID {
			t.Fatalf("the rerun x %+v: %v", k, err)
		}
		git(t, h.primary, "rev-parse", "--verify", "refs/heads/munsu/x-soldier-1")
	})
	t.Run("a create in flight holds the id", func(t *testing.T) {
		t.Parallel()
		h, _ := moved(t, func(h *fixture) {
			os.MkdirAll(h.e.Home.Path("tasks", ".done"), 0o700)
			if err := os.Rename(h.e.Home.Path("tasks", "x"), h.e.Home.Path("tasks", ".done", "x.1700000000")); err != nil {
				t.Fatal(err)
			}
			os.Mkdir(h.e.Home.Path("tasks", "x"), 0o700)
		})
		if r, err := Stop(context.Background(), h.e, "x", StopOpts{}); err != nil || !r.Already {
			t.Fatalf("the stale stop over a create in flight: %+v, %v", r, err)
		}
		if ents, err := os.ReadDir(h.e.Home.Path("tasks", "x")); err != nil || len(ents) != 0 {
			t.Fatalf("the create in flight's dir %v: %v", ents, err)
		}
	})
}

// TestManageLock: a managed action acts only while its requester is not retired and its
// target still descends from it, by the chain it flocked; a no-op stop answers the same. It
// flocks every task from the requester's down to the target, so a grandchild's restart waits
// for its parent's flock.
func TestManageLock(t *testing.T) {
	t.Parallel()
	kidYAML := func(f *fixture) string { return f.e.Home.Path("tasks", "kid", "task.yaml") }
	for _, tc := range []struct {
		name string
		// between runs after lockFor's first walk, before its flocks.
		setup, between func(f *fixture)
		err            string
	}{
		{"a child reparented before the act", func(f *fixture) {
			if err := reparent(f.e, "kid", "lead:%1"); err != nil {
				f.t.Fatal(err)
			}
		}, nil, "task kid does not descend from boss/captain-1"},
		{"a child that still descends", func(*fixture) {}, nil, ""},
		{"a child unreadable at the first walk", func(f *fixture) { os.Rename(kidYAML(f), kidYAML(f)+".x") },
			func(f *fixture) { os.Rename(kidYAML(f)+".x", kidYAML(f)) }, "task kid does not descend from boss/captain-1"},
		{"a requester whose own task's parent is unreadable", func(f *fixture) {
			tk, _ := Load(f.e, "boss")
			tk.Parent = "gone/captain-1"
			tk.save()
		}, nil, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			f.boss("children: {layouts: [duo]}\n")
			f.kid("boss/captain-1", "kid", "duo")
			tc.setup(f)
			if tc.between != nil {
				once(&f.e.Sys.beforeLock, func() { tc.between(f) })
			}
			n := len(f.host.spawned)
			err := Restart(context.Background(), f.e, "kid", "soldier-1", false, "", "boss/captain-1")
			want(t, err, tc.err)
			if acted := len(f.host.spawned) > n; acted != (tc.err == "") {
				t.Fatalf("respawned %v", f.host.spawned[n:])
			}
		})
	}
	for _, tc := range []struct {
		name string
		// seat is the child's seat the managed stop names, retired before it; "" stops the
		// whole child, stopped before it with a pending apply when apply is set. notifying runs a
		// managed retry while that stop waits to notify the parent, holding the parent's flock.
		seat                     string
		apply, retire, notifying bool
		err                      string
	}{
		{"a stopped child's pending apply, its requester retired", "", true, true, false, "the requesting seat is retired"},
		{"a stopped child's pending apply, its requester live", "", true, false, false, ""},
		{"a stopped child's pending apply retried as the stop notifies the parent", "", true, false, true, ""},
		{"a stopped child with no apply left, its requester retired", "", false, true, false, "the requesting seat is retired"},
		{"a stopped child with no apply left, its requester live", "", false, false, false, ""},
		{"a child's retired seat, its requester retired", "captain-2", false, true, false, "the requesting seat is retired"},
		{"a child's retired seat, its requester live", "captain-2", false, false, false, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			forge := ""
			if tc.apply {
				forge = f.fakePlugin("forge", "hooks: [stop]", map[string]string{"stop": `{"refuse":"remote down"}`})
			}
			f.boss("children: {layouts: [duo, post]}\n")
			if _, err := Spawn(context.Background(), f.e, "boss", "captain", "", "lead", ""); err != nil {
				t.Fatal(err)
			}
			if tc.seat == "" {
				f.kid("boss/captain-2", "kid", "duo")
				var rerr error
				if tc.notifying {
					once(&f.e.Sys.beforeParentLock, func() {
						os.Remove(filepath.Join(forge, "stop.out"))
						_, rerr = Stop(context.Background(), f.e, "kid", StopOpts{Requester: "boss/captain-2"})
					})
				}
				stopped := make(chan error, 1)
				go func() { _, err := Stop(context.Background(), f.e, "kid", StopOpts{}); stopped <- err }()
				var err error
				select {
				case err = <-stopped:
				case <-time.After(10 * time.Second):
					t.Fatal("the stop and the requester's retry wait on each other's flocks")
				}
				if want(t, rerr, ""); tc.apply {
					want(t, err, "stop apply failed for forge")
					os.Remove(filepath.Join(forge, "stop.out"))
				} else if err != nil {
					t.Fatal(err)
				}
			} else {
				f.kid("boss/captain-2", "kid", "post")
				if _, err := Spawn(context.Background(), f.e, "kid", "captain", "", "lead", ""); err != nil {
					t.Fatal(err)
				}
				if _, err := Stop(context.Background(), f.e, "kid", StopOpts{Seat: tc.seat}); err != nil {
					t.Fatal(err)
				}
			}
			if tc.retire {
				if _, err := Stop(context.Background(), f.e, "boss", StopOpts{Seat: "captain-2", Children: "reparent"}); err != nil {
					t.Fatal(err)
				}
			}
			_, err := Stop(context.Background(), f.e, "kid", StopOpts{Seat: tc.seat, Requester: "boss/captain-2"})
			want(t, err, tc.err)
			if tc.apply {
				_, perr := os.Lstat(filepath.Join(f.stopped("kid")[0], "pending-apply.yaml"))
				if retried := perr != nil; retried != (tc.err == "") {
					t.Fatalf("apply retried %v", retried)
				}
			}
		})
	}
	for _, tc := range []struct {
		name string
		// race creates kid between Child's existence check and Start's, as the requester's
		// child or as the lead's own task when "root"; "" creates it before the request.
		race   string
		retire bool
		err    string
	}{
		{"a start request for a live child, its requester retired before the flocks", "", true, "the requesting seat is retired"},
		{"a start request for a live child, its requester live", "", false, ""},
		{"a start request with no text that loses the create race, its requester retired", "child", true, "the requesting seat is retired"},
		{"a start request with no text that loses the create race, its requester live", "child", false, ""},
		{"a start request with no text that loses the create race to the lead's task", "root", false, "task kid does not descend from boss/captain-2"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			f.boss("children: {layouts: [duo]}\n")
			if _, err := Spawn(context.Background(), f.e, "boss", "captain", "", "lead", ""); err != nil {
				t.Fatal(err)
			}
			n := 0
			create := func() {
				if tc.race == "root" {
					if _, err := Start(context.Background(), f.e, StartOpts{ID: "kid", Brief: "x", Project: f.project, Layout: "duo"}); err != nil {
						t.Fatal(err)
					}
				} else {
					f.kid("boss/captain-2", "kid", "duo")
				}
				f.host.state["kid/soldier-1"] = pane.Dead
				n = len(f.host.spawned)
			}
			retire := func() {
				if _, err := Stop(context.Background(), f.e, "boss", StopOpts{Seat: "captain-2", Children: "reparent"}); err != nil {
					t.Error(err)
				}
			}
			brief := "child work"
			if tc.race == "" {
				create()
				if tc.retire {
					once(&f.e.Sys.beforeLock, retire)
				}
			} else {
				brief = ""
				once(&f.e.Sys.beforeStart, func() {
					create()
					if tc.retire {
						retire()
					}
				})
			}
			_, err := Child(context.Background(), f.e, "boss/captain-2", StartOpts{ID: "kid", Brief: brief, Layout: "duo"})
			want(t, err, tc.err)
			if acted := len(f.host.spawned) > n; acted != (tc.err == "") {
				t.Fatalf("respawned %v", f.host.spawned[n:])
			}
		})
	}
	t.Run("a grandchild waits for its parent's flock", func(t *testing.T) {
		t.Parallel()
		f := newFixture(t)
		f.boss("children: {layouts: [duo, post], depth: 2}\n")
		f.kid("boss/captain-1", "kid", "post")
		f.kid("kid/captain-1", "gk", "duo")
		lk, err := store.LockTasks(f.e.Home, []string{"kid"})
		if err != nil {
			t.Fatal(err)
		}
		done := make(chan error, 1)
		go func() { done <- Restart(context.Background(), f.e, "gk", "soldier-1", false, "", "boss/captain-1") }()
		select {
		case err := <-done:
			t.Fatalf("a managed restart of gk ran under kid's flock: %v", err)
		case <-time.After(300 * time.Millisecond):
		}
		lk.Unlock()
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	})
}

// TestManagedReview: a managed review, by the seat whose child t1 is, opens a round only after
// STALLED or once the hand-in head moved past the last round's sha; at the base sha it meets
// Review's own refusal; the lead's review may re-roll any round.
func TestManagedReview(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		setup   func(f *fixture, tk *Task, tree string)
		managed bool
		err     string
	}{
		{"head at the base", func(*fixture, *Task, string) {}, true, "is still the task's base sha"},
		{"head moved from the base", func(f *fixture, _ *Task, tree string) { f.commit(tree, "b.txt") }, true, ""},
		{"FAIL on the head", func(f *fixture, tk *Task, tree string) { f.round(tk, f.commit(tree, "b.txt"), "FAIL") }, true, "(FAIL); a managed review runs only after STALLED"},
		{"FAIL, then a new commit", func(f *fixture, tk *Task, tree string) {
			f.round(tk, f.commit(tree, "b.txt"), "FAIL")
			f.commit(tree, "c.txt")
		}, true, ""},
		{"open round on the head", func(f *fixture, tk *Task, tree string) { f.round(tk, f.commit(tree, "b.txt"), "") }, true, "(open)"},
		{"STALLED on the head", func(f *fixture, tk *Task, tree string) { f.round(tk, f.commit(tree, "b.txt"), "STALLED") }, true, ""},
		{"the lead re-rolls a FAIL", func(f *fixture, tk *Task, tree string) { f.round(tk, f.commit(tree, "b.txt"), "FAIL") }, false, ""},
		{"the project's path is gone", func(f *fixture, _ *Task, _ string) { os.Rename(f.primary, f.primary+".gone") }, false,
			"repo of project p does not exist; fix it with munsu config edit --file PATH, PATH holding the whole new file, or with munsu config edit --editor, then run the command again"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			f.boss("children: {layouts: [duo]}\n")
			tk := f.kid("boss/captain-1", "t1", "duo")
			s, _ := tk.seat("soldier-1")
			tc.setup(f, tk, s.Tree.Path)
			before, _ := tk.Rounds()
			by := ""
			if tc.managed {
				by = "boss/captain-1"
			}
			_, _, err := Review(context.Background(), f.e, "t1", by)
			want(t, err, tc.err)
			rs, _ := tk.Rounds()
			if tc.err != "" && len(rs) != len(before) || tc.err == "" && (len(rs) != len(before)+1 || rs[len(rs)-1].Sha != git(t, s.Tree.Path, "rev-parse", "HEAD")) {
				t.Fatalf("rounds %v, before %v", rs, before)
			}
		})
	}
}

// round writes round 1 on sha with outcome, or open when outcome is "".
func (f *fixture) round(tk *Task, sha, outcome string) {
	data := fmt.Sprintf("1 %s open\n", sha)
	if outcome != "" {
		data += fmt.Sprintf("1 %s %s\n", sha, outcome)
	}
	os.WriteFile(filepath.Join(tk.dir, "round"), []byte(data), 0o600)
}

// TestResumeFleet: resuming a standing task resumes its own seats, then its live descendants
// depth-first; a task outside its tree is left alone.
func TestResumeFleet(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.boss("children: {layouts: [duo, post], depth: 2}\n")
	f.kid("boss/captain-1", "k1", "post")
	f.kid("k1/captain-1", "gk", "duo")
	f.kid("boss/captain-1", "k2", "duo")
	f.mustStart("other")
	for tag := range f.host.state {
		f.host.state[tag] = pane.Dead
	}
	f.host.spawned = nil
	if _, err := Start(context.Background(), f.e, StartOpts{ID: "boss"}); err != nil {
		t.Fatal(err)
	}
	if want := []string{"boss/captain-1", "k1/captain-1", "gk/soldier-1", "k2/soldier-1"}; !slices.Equal(f.host.spawned, want) {
		t.Fatalf("resume spawned %v, want %v", f.host.spawned, want)
	}
}

// TestCouncilChild: a council child convenes on resume like a root council, and --children
// stop releases its ended round's trees with the rest.
func TestCouncilChild(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	os.WriteFile(f.e.Home.Path("layouts", "board.yaml"), []byte(board), 0o600)
	f.boss("children: {layouts: [board]}\n")
	c := f.kid("boss/captain-1", "c1", "board")
	for _, d := range []string{filepath.Join(c.dir, "round"), filepath.Join(c.dir, "seats"), f.e.Home.Path("trees", "c1")} {
		os.RemoveAll(d)
	}
	for tag := range f.host.state {
		f.host.state[tag] = pane.Dead
	}
	n := len(f.host.spawned)
	if _, err := Start(context.Background(), f.e, StartOpts{ID: "boss"}); err != nil {
		t.Fatal(err)
	}
	if want := []string{"boss/captain-1", "c1/advisor-1.r1", "c1/advisor-2.r1"}; !slices.Equal(f.host.spawned[n:], want) {
		t.Fatalf("resume spawned %v, want %v", f.host.spawned[n:], want)
	}
	conclude(t, f, c)
	adv := must(must(Load(f.e, "c1")).seat("advisor-1.r1")).Tree.Path
	if _, err := Stop(context.Background(), f.e, "boss", StopOpts{Children: "stop"}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(adv); adv == "" || !os.IsNotExist(err) || len(f.live()) != 0 {
		t.Fatalf("advisor tree %q: %v, live %v", adv, err, f.live())
	}
}

// TestChildLeadHarness: a child's role with no harness runs the requesting seat's harness, not
// the ancestor process's, unless the request names one with --harness.
func TestChildLeadHarness(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ name, flag, want string }{
		{"the requesting seat's harness", "", "fake"},
		{"--harness over the seat's", "fake2", "fake2"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			fake2 := strings.NewReplacer("name: fake", "name: fake2", "fakeagent", "fake2agent").Replace(fakeHarness)
			os.WriteFile(f.e.Home.Path("harnesses", "fake2.yaml"), []byte(fake2), 0o600)
			os.WriteFile(filepath.Join(filepath.Dir(f.primary), "bin", "fake2agent"), []byte("#!/bin/sh\nexit 1\n"), 0o700)
			v, _ := os.ReadFile(f.e.Home.Path("verified.yaml"))
			os.WriteFile(f.e.Home.Path("verified.yaml"), []byte(string(v)+strings.NewReplacer("harness: fake,", "harness: fake2,", argsKey(fakeHarness, "", ""), argsKey(fake2, "", "")).Replace(strings.TrimPrefix(string(v), "rows:\n"))), 0o600)
			f.e.Ancestry = func() ([]string, error) { return []string{"fake2agent"}, nil }
			f.boss("children: {layouts: [duo]}\n")
			f.leadless()
			if _, err := Child(context.Background(), f.e, "boss/captain-1", StartOpts{ID: "kid", Brief: "child work", Layout: "duo", Harness: tc.flag}); err != nil {
				t.Fatal(err)
			}
			k, _ := Load(f.e, "kid")
			s, _ := k.seat("soldier-1")
			if !slices.Equal(k.Layout.Roles["soldier"].Harness, []string{tc.want}) || !slices.Equal(k.Layout.Roles["reviewer"].Harness, []string{tc.want}) || s.Harness != tc.want {
				t.Fatalf("roles %+v, seat harness %s; want %s", k.Layout.Roles, s.Harness, tc.want)
			}
		})
	}
}
