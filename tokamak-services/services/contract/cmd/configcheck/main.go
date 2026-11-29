// Command configcheck validates the process environment without starting peers.
package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"sort"
	"strings"

	"tokamak/contract/configenv"
)

func main() {
	service := flag.String("service", "", "gateway, auth, core or billing")
	stdin := flag.Bool("stdin-json", false, "read an environment object from stdin instead of the process")
	flag.Parse()
	values := map[string]string{}
	if *stdin {
		if err := json.NewDecoder(os.Stdin).Decode(&values); err != nil {
			fmt.Fprintln(os.Stderr, "invalid environment JSON (details suppressed)")
			os.Exit(1)
		}
	} else {
		for _, pair := range os.Environ() {
			k, v, _ := strings.Cut(pair, "=")
			values[k] = v
		}
	}
	resolved, warnings, err := configenv.Resolve(*service, values)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	keys := make([]string, 0, len(resolved))
	for key := range resolved {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	_ = json.NewEncoder(os.Stdout).Encode(struct {
		Service  string   `json:"service"`
		Keys     []string `json:"resolved_reader_keys"`
		Warnings []string `json:"warnings"`
	}{*service, keys, warnings})
}
