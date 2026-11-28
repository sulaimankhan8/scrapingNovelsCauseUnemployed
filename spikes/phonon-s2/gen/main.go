// Command gen writes the S1/S5 benchmark units (the same three chapters,
// first 60 units each, glossary respelled) to units.txt for the phone.
package main

import (
	"fmt"
	"os"
	"strings"

	"novelarchiver/internal/library"
	"novelarchiver/internal/narrate"
	"novelarchiver/internal/narrate/lexicon"
)

func main() {
	st, err := library.Open(library.DefaultRoot())
	if err != nil {
		panic(err)
	}
	g := lexicon.New(lexicon.Starter())
	var b strings.Builder
	for _, ref := range []struct {
		slug string
		n    int
	}{{"endless-leveling-done-right", 3}, {"investing-in-my-crippled-wife-every-return-makes-me-stronger", 4}, {"endless-leveling-done-right", 300}} {
		bk, err := st.Load(ref.slug)
		if err != nil {
			panic(err)
		}
		body, err := st.ReadChapter(ref.slug, ref.n)
		if err != nil {
			panic(err)
		}
		title := ""
		for _, c := range bk.Chapters {
			if c.Number == ref.n {
				title = c.Title
			}
		}
		s, _ := narrate.Build(body, narrate.Options{Chapter: ref.n, Title: title})
		us := narrate.Units(s, 0, narrate.DefaultChunk)
		if len(us) > 60 {
			us = us[:60]
		}
		for _, u := range us {
			fmt.Fprintf(&b, "%d\t%s\n", ref.n, strings.ReplaceAll(g.Respell(u.Text), "\n", " "))
		}
	}
	if err := os.WriteFile(os.Args[1], []byte(b.String()), 0o644); err != nil {
		panic(err)
	}
}
