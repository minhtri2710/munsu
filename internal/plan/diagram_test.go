package plan

import (
	"fmt"
	"os"
	"reflect"
	"strings"
	"testing"

	"github.com/minhtri2710/munsu/internal/task"
)

func TestDraw(t *testing.T) {
	e, other := env(t), task.NewUUID()
	e.Chat = task.NewUUID()
	for _, id := range []string{e.Chat, other} {
		if err := os.MkdirAll(e.Home.Chats(id), 0o700); err != nil {
			t.Fatal(err)
		}
		want(t, task.SaveChat(e.Home, task.Chat{ID: id}), "")
	}
	many := func(n int, line string) string {
		var b strings.Builder
		for i := range n {
			fmt.Fprintf(&b, line+"\n", i)
		}
		return b.String()
	}
	boxes := "boxes:\n" + many(maxBoxes, "- {id: b%d}")
	arrows := func(n int) string {
		s := boxes + "arrows:\n"
		for i := range n {
			s += fmt.Sprintf("- {from: b%d, to: b%d}\n", i/maxBoxes, i%maxBoxes)
		}
		return s
	}
	const flow = "boxes: [{id: form, text: Login form}, {id: check, text: 'Password right?'}]\narrows: [{from: form, to: check}, {from: check, to: form, text: wrong}]\n"
	_, err := Draw(e, "flow", []byte(flow))
	want(t, err, "")
	was, err := Drawn(e, "flow")
	want(t, err, "")
	if len(was.Boxes) != 2 || len(was.Arrows) != 2 || was.NewBoxes != nil || was.NewArrows != nil {
		t.Fatalf("drawn %+v", was)
	}
	for _, tc := range []struct{ name, bad, sub, good string }{
		{"a bare question", "boxes: [{id: a, text: Right?}]", "not YAML…in quotes", `boxes: [{id: a, text: "Right?"}]`},
		{"no box", "boxes: []", "1 to 40 boxes", "boxes: [{id: a}]"},
		{"too many boxes", boxes + "- {id: more}\n", "1 to 40 boxes, not 41", boxes},
		{"too many arrows", arrows(maxArrows + 1), "at most 80 arrows", arrows(maxArrows)},
		{"another field", "boxes: [{id: a, link: 'http://x'}]", "link…send only boxes", "boxes: [{id: a, text: 'http://x'}]"},
		{"a box id", "boxes: [{id: a b}]", "a b", "boxes: [{id: a_b}]"},
		{"one id twice", "boxes: [{id: a}, {id: a}]", "two boxes", "boxes: [{id: a}, {id: A}]"},
		{"an arrow to nothing", "boxes: [{id: a}]\narrows: [{from: a, to: b}]", "leads to no box", "boxes: [{id: a}]\narrows: [{from: a, to: a}]"},
		{"one arrow twice", "boxes: [{id: a}]\narrows: [{from: a, to: a}, {from: a, to: a, text: x}]", "two arrows", "boxes: [{id: a}, {id: b}]\narrows: [{from: a, to: b}, {from: b, to: a}]"},
		{"a long text", "boxes: [{id: a, text: " + strings.Repeat("é", maxBoxText+1) + "}]", "over 120", "boxes: [{id: a, text: " + strings.Repeat("é", maxBoxText) + "}]"},
		{"a long arrow", "boxes: [{id: a}]\narrows: [{from: a, to: a, text: " + strings.Repeat("x", maxArrowText+1) + "}]", "over 24", "boxes: [{id: a}]\narrows: [{from: a, to: a, text: " + strings.Repeat("x", maxArrowText) + "}]"},
		{"a control character", `boxes: [{id: a, text: "x\e[2J"}]`, "U+001B", `boxes: [{id: a, text: "<b>x</b>"}]`},
		{"a hidden character", `boxes: [{id: a}]` + "\n" + `arrows: [{from: a, to: a, text: "\u202E"}]`, "U+202E", "boxes: [{id: a}]\narrows: [{from: a, to: a, text: ü}]"},
		{"an anchor", "boxes: [{id: &x a}, {id: *x}]", "anchor", "boxes: [{id: a}, {id: x}]"},
		{"too much text", "boxes: [{id: a}] #" + strings.Repeat("x", MaxDrawing), "over 32768 bytes", "boxes: [{id: a}] #x"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := Draw(e, "flow", []byte(tc.bad))
			want(t, err, tc.sub)
			if now, err := Drawn(e, "flow"); err != nil || !reflect.DeepEqual(now, was) {
				t.Fatalf("a refused drawing left %+v, %v", now, err)
			}
			_, err = parseDrawing([]byte(tc.good))
			want(t, err, "")
		})
	}

	// What is new is marked, and stays so until something changes.
	const otp = "boxes: [{id: form, text: Login form}, {id: code, text: Enter the code}, {id: check, text: 'Code right?'}]\narrows: [{from: form, to: code}, {from: code, to: check}, {from: check, to: form, text: wrong}]\n"
	for range 2 {
		now, err := Draw(e, "flow", []byte(otp))
		want(t, err, "")
		if got := fmt.Sprint(now.NewBoxes, now.NewArrows); got != "[code check] [[form code] [code check]]" {
			t.Fatalf("new: %s", got)
		}
	}

	for _, tc := range []struct {
		name, as, chat, seat, sub string
	}{
		{"a path", "../flow", e.Chat, "", "not valid"},
		{"no chat", "flow", "", "", "this is none…chat of munsu serve"},
		{"a seat", "flow", e.Chat, "soldier-1", "this is none"},
		{"a chat that is gone", "flow", task.NewUUID(), "", "no chat"},
		{"another chat's", "flow", other, "", "no diagram…none yet"},
		{"its own", "flow", e.Chat, "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := e
			e.Chat, e.Seat = tc.chat, tc.seat
			_, err := Drawn(e, tc.as)
			want(t, err, tc.sub)
		})
	}

	for i := range maxDiagrams - 1 {
		_, err := Draw(e, fmt.Sprintf("more-%d", i), []byte("boxes: [{id: a}]"))
		want(t, err, "")
	}
	_, err = Draw(e, "one-more", []byte(flow))
	want(t, err, "20 diagrams…draw over one of more-18")
	// One that does not read keeps the others, and is drawn over.
	want(t, os.WriteFile(e.Home.Chats(e.Chat, "diagrams", "flow.yaml"), []byte("boxes: 3\n"), 0o600), "")
	if ds, err := Diagrams(e.Home, e.Chat); len(ds) != maxDiagrams-1 || err == nil || ds[0].Name != "more-18" {
		t.Fatalf("%d diagrams, %v", len(ds), err)
	}
	_, err = Draw(e, "flow", []byte(flow))
	want(t, err, "")
}
