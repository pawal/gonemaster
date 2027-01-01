// Command tag-coverage counts the emittable tags that engine tests assert, from the records tagcover writes.
package main

import (
	"cmp"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"text/tabwriter"

	"codeberg.org/pawal/gonemaster/internal/tagcover"
	"codeberg.org/pawal/gonemaster/tools/specifications/internal/specdata"
)

type triple struct {
	module, testcase, tag string
}

type moduleRow struct {
	name                          string
	tags, tagsCovered             int
	testcaseTags, testcaseCovered int
}

type uncoveredTag struct {
	triple
	elsewhere bool
}

type coverage struct {
	tags, tagsCovered             int
	testcaseTags, testcaseCovered int
	modules                       []moduleRow
	uncovered                     []uncoveredTag
	undeclared                    []triple
}

func main() {
	dir := flag.String("dir", "", "Directory of tag coverage records")
	uncovered := flag.Bool("uncovered", false, "List the testcase tags no test asserts")
	page := flag.String("page", "", "Also write the totals to this file as a documentation page")
	commit := flag.String("commit", "", "Commit named on the page")
	flag.Parse()

	if err := run(os.Stdout, specdata.KnownTagsByModule(), *dir, *uncovered, *page, *commit); err != nil {
		_, _ = fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run(w io.Writer, modules map[string]map[string][]string, dir string, listUncovered bool, page, commit string) error {
	if dir == "" {
		return errors.New("-dir is required")
	}
	records, err := tagcover.Read(dir)
	if err != nil {
		return err
	}
	if len(records) == 0 {
		return fmt.Errorf("no records in %s: run go test -count=1 with %s set", dir, tagcover.Env)
	}
	c := count(modules, records)
	if err := render(w, c, listUncovered); err != nil {
		return err
	}
	if page == "" {
		return nil
	}
	return os.WriteFile(page, []byte(renderPage(c, commit)), 0o644)
}

func count(modules map[string]map[string][]string, records []tagcover.Record) coverage {
	declared := map[triple]bool{}
	declaredTags := map[string]bool{}
	for module, testcases := range modules {
		for testcase, tags := range testcases {
			for _, tag := range tags {
				declared[triple{module, testcase, tag}] = true
				declaredTags[tag] = true
			}
		}
	}

	asserted := map[triple]bool{}
	assertedTags := map[string]bool{}
	undeclared := map[triple]bool{}
	for _, r := range records {
		key := triple{r.Module, r.Testcase, r.Tag}
		// Only an entry from a real testcase counts; fixtures and SYSTEM entries do not.
		if _, ok := modules[r.Module][r.Testcase]; !ok || !declaredTags[r.Tag] {
			continue
		}
		asserted[key] = true
		assertedTags[r.Tag] = true
		if !declared[key] {
			undeclared[key] = true
		}
	}

	var c coverage
	c.tags = len(declaredTags)
	for tag := range declaredTags {
		if assertedTags[tag] {
			c.tagsCovered++
		}
	}
	for module, testcases := range modules {
		row := moduleRow{name: module}
		moduleTags := map[string]bool{}
		for testcase, tags := range testcases {
			for _, tag := range tags {
				moduleTags[tag] = true
				row.testcaseTags++
				key := triple{module, testcase, tag}
				if asserted[key] {
					row.testcaseCovered++
				} else {
					c.uncovered = append(c.uncovered, uncoveredTag{key, assertedTags[tag]})
				}
			}
		}
		row.tags = len(moduleTags)
		for tag := range moduleTags {
			if assertedTags[tag] {
				row.tagsCovered++
			}
		}
		c.testcaseTags += row.testcaseTags
		c.testcaseCovered += row.testcaseCovered
		c.modules = append(c.modules, row)
	}
	for key := range undeclared {
		c.undeclared = append(c.undeclared, key)
	}

	slices.SortFunc(c.modules, func(a, b moduleRow) int { return cmp.Compare(a.name, b.name) })
	slices.SortFunc(c.uncovered, func(a, b uncoveredTag) int { return compareTriples(a.triple, b.triple) })
	slices.SortFunc(c.undeclared, compareTriples)
	return c
}

func compareTriples(a, b triple) int {
	return cmp.Or(cmp.Compare(a.module, b.module), cmp.Compare(a.testcase, b.testcase), cmp.Compare(a.tag, b.tag))
}

func percent(n, total int) string {
	if total == 0 {
		return "-"
	}
	return fmt.Sprintf("%.1f%%", 100*float64(n)/float64(total))
}

const pageIntro = `---
title: "Tag Coverage"
---

Each gonemaster testcase reports its findings as message tags. This page shows how
many of those tags the engine unit tests assert. CI writes it from the test run of
the latest commit on the main branch.

- **Tags**: the tag is asserted in at least one testcase. A tag that several
  testcases declare counts once.
- **Testcase tags**: the tag is asserted in each testcase that declares it.

A test that only asserts the absence of a tag does not count.

`

// renderPage returns the totals as a Hugo page.
func renderPage(c coverage, commit string) string {
	var b strings.Builder
	b.WriteString(pageIntro)
	if commit != "" {
		fmt.Fprintf(&b, "Commit: [`%.8s`](https://codeberg.org/pawal/gonemaster/commit/%s)\n\n", commit, commit)
	}
	b.WriteString("| Module | Tags | | Testcase tags | |\n|---|---:|---:|---:|---:|\n")
	for _, row := range append(slices.Clone(c.modules),
		moduleRow{"**Total**", c.tags, c.tagsCovered, c.testcaseTags, c.testcaseCovered}) {
		fmt.Fprintf(&b, "| %s | %d/%d | %s | %d/%d | %s |\n", row.name,
			row.tagsCovered, row.tags, percent(row.tagsCovered, row.tags),
			row.testcaseCovered, row.testcaseTags, percent(row.testcaseCovered, row.testcaseTags))
	}
	return b.String()
}

func render(w io.Writer, c coverage, listUncovered bool) error {
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	fmt.Fprintf(tw, "Emittable tags asserted by an engine test:\t%d/%d\t%s\n", c.tagsCovered, c.tags, percent(c.tagsCovered, c.tags))
	fmt.Fprintf(tw, "Testcase tags asserted in their testcase:\t%d/%d\t%s\n", c.testcaseCovered, c.testcaseTags, percent(c.testcaseCovered, c.testcaseTags))
	if err := tw.Flush(); err != nil {
		return err
	}

	fmt.Fprintln(w)
	tw = tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "module\ttags\t\ttestcase tags")
	for _, row := range c.modules {
		fmt.Fprintf(tw, "%s\t%d/%d\t%s\t%d/%d\t%s\n", row.name,
			row.tagsCovered, row.tags, percent(row.tagsCovered, row.tags),
			row.testcaseCovered, row.testcaseTags, percent(row.testcaseCovered, row.testcaseTags))
	}
	if err := tw.Flush(); err != nil {
		return err
	}

	if len(c.undeclared) > 0 {
		fmt.Fprintln(w)
		fmt.Fprintln(w, "Asserted under a testcase whose Metadata() does not declare the tag:")
		for _, key := range c.undeclared {
			fmt.Fprintf(w, "  %s %s %s\n", key.module, key.testcase, key.tag)
		}
	}

	if listUncovered {
		fmt.Fprintln(w)
		fmt.Fprintln(w, "Testcase tags no test asserts in their testcase:")
		for _, u := range c.uncovered {
			suffix := ""
			if u.elsewhere {
				suffix = " (asserted in another testcase)"
			}
			fmt.Fprintf(w, "  %s %s %s%s\n", u.module, u.testcase, u.tag, suffix)
		}
	}
	return nil
}
