// Copyright The FastCluster Authors.
// SPDX-License-Identifier: Apache-2.0

// Command conformance reads the results of the upstream conformance tests and compares them with the known failures.
package main

import (
	"bufio"
	"encoding/xml"
	"errors"
	"flag"
	"fmt"
	"os"
	"slices"
	"strings"
)

type testCase struct {
	Name    string `xml:"name,attr"`
	Status  string `xml:"status,attr"`
	Failure struct {
		Message string `xml:"message,attr"`
	} `xml:"failure"`
}

func main() {
	mode := flag.String("mode", "", "name of the run")
	known := flag.String("known", "", "file with the known failures: a line with # is a reason, the lines below it are tests")
	flag.Parse()
	if err := run(*mode, *known, flag.Args()); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run(mode, knownFile string, files []string) error {
	reasons, err := readKnown(knownFile)
	if err != nil {
		return err
	}
	results, messages := map[string]string{}, map[string]string{}
	for _, file := range files {
		data, err := os.ReadFile(file)
		if err != nil {
			return err
		}
		var report struct {
			Suites []struct {
				Cases []testCase `xml:"testcase"`
			} `xml:"testsuite"`
		}
		if err := xml.Unmarshal(data, &report); err != nil {
			return fmt.Errorf("%s: %w", file, err)
		}
		for _, suite := range report.Suites {
			for _, c := range suite.Cases {
				if name, ok := strings.CutPrefix(c.Name, "[It] "); ok && c.Status != "skipped" && c.Status != "pending" {
					results[name] = c.Status
					messages[name] = strings.Join(strings.Fields(c.Failure.Message), " ")
				}
			}
		}
	}
	passed, failed, fresh, fixed := 0, map[string][]string{}, []string{}, []string{}
	for name, status := range results {
		reason, isKnown := reasons[name]
		switch {
		case status != "passed" && isKnown:
			failed[reason] = append(failed[reason], name)
		case status != "passed":
			fresh = append(fresh, fmt.Sprintf("%s\n    %s: %.400s", name, status, messages[name]))
		case isKnown:
			fixed = append(fixed, name)
			fallthrough
		default:
			passed++
		}
	}
	fmt.Printf("%s: %d tests ran, %d passed, %d failed\n", mode, len(results), passed, len(results)-passed)
	for reason, tests := range failed {
		show(reason, tests)
	}
	show("not known", fresh)
	show("known, but passed", fixed)
	if len(results) == 0 || len(fresh) > 0 {
		return errors.New("the result differs from the known one")
	}
	return nil
}

func show(title string, tests []string) {
	if len(tests) == 0 {
		return
	}
	slices.Sort(tests)
	fmt.Printf("\n%s: %d\n  %s\n", title, len(tests), strings.Join(tests, "\n  "))
}

func readKnown(file string) (map[string]string, error) {
	f, err := os.Open(file)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	known, reason := map[string]string{}, ""
	for s := bufio.NewScanner(f); s.Scan(); {
		line := strings.TrimSpace(s.Text())
		if text, ok := strings.CutPrefix(line, "# "); ok {
			reason = text
		} else if line != "" {
			known[line] = reason
		}
	}
	return known, nil
}
