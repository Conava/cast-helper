package main

import (
	"fmt"
	"slices"
	"strings"
	"testing"
)

func TestMergedCommandsKeepTheirMeaning(t *testing.T) {
	step, back, show := command{Cmd: "next"}, command{Cmd: "previous"}, command{Cmd: "repeat", Repeat: "show"}
	seek, off, jump := command{Cmd: "seek"}, command{Cmd: "repeat"}, func(i int) command { return command{Cmd: "jump", Index: i} }
	edit := func(files ...string) command { return command{Cmd: "edit", sources: asSources(files...)} }
	for name, c := range map[string]struct {
		in   []command
		want string
	}{
		"a seek for a song that is skipped":    {[]command{step, seek, back}, ""},
		"a seek for the song that plays":       {[]command{seek, step, back}, "seek"},
		"a seek after a jump":                  {[]command{step, seek, jump(1), seek}, "jump1 seek"},
		"a seek for a song an edit replaces":   {[]command{step, seek, edit("/a")}, "edit"},
		"an empty edit":                        {[]command{jump(1), edit()}, "jump1"},
		"a jump past the end":                  {[]command{step, jump(3)}, "step1 jump3"},
		"a jump in the edited queue":           {[]command{jump(1), edit("/a", "/b", "/c", "/d"), jump(2), jump(3)}, "edit jump3"},
		"a step past the end while it repeats": {[]command{show, step, off}, "repeat step1 repeat"},
		"steps with different repeats":         {[]command{show, step, off, step}, "repeat step1 repeat step1"},
		"repeats that come together":           {[]command{step, show, off}, "step1 repeat"},
	} {
		o := newOrders()
		for _, in := range c.in {
			o.add(in, 3)
		}
		var got []string
		for w, ok := o.take(); ok; w, ok = o.take() {
			if w.Cmd == "step" || w.Cmd == "jump" {
				w.Cmd += fmt.Sprint(w.Index)
			}
			got = append(got, w.Cmd)
		}
		if s := strings.Join(got, " "); s != c.want {
			t.Errorf("%s: %q, want %q", name, s, c.want)
		}
	}
}

func TestMissedCommands(t *testing.T) {
	names := func(o *orders) (s []string) {
		for c, ok := o.take(); ok; c, ok = o.take() {
			s = append(s, c.Cmd)
		}
		return s
	}
	for name, c := range map[string]struct{ waiting, later, want []string }{
		"come before the others":     {[]string{"repeat"}, []string{"slideshow"}, []string{"pause", "repeat", "slideshow"}},
		"a newer one waits":          {[]string{"resume"}, nil, []string{"resume"}},
		"a newer one comes":          {nil, []string{"resume"}, []string{"resume"}},
		"another item is to be next": {[]string{"next"}, nil, []string{"step"}},
		"another item is asked for":  {nil, []string{"jump"}, []string{"jump"}},
	} {
		o := newOrders()
		for _, w := range c.waiting {
			o.add(command{Cmd: w}, 3)
		}
		o.miss(command{Cmd: "pause"})
		for _, w := range c.later {
			o.add(command{Cmd: w}, 3)
		}
		o.again(func(command, refusal) bool { return true })
		if got := names(o); !slices.Equal(got, c.want) {
			t.Errorf("%s: %v, want %v", name, got, c.want)
		}
	}
}
