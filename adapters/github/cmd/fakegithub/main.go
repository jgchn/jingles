// Command fakegithub serves the fake GitHub (githubtest) for the end-to-end
// job: GitHub's API over one repo at /, its git remote at /git, GET
// /_fake/calls listing the calls it answered, and POST /_fake/seed opening
// more PRs and issues (a githubtest.Seed as JSON, reviews of mine included; it
// answers their numbers). The GitHub adapter reaches it with wire.EnvAPIURL
// set to this server's URL and wire.EnvGitURL to it with /git.
package main

import (
	"encoding/json"
	"flag"
	"log"
	"net/http"
	"os"
	"path/filepath"

	"github.com/jgchn/jingles/adapters/github/githubtest"
)

func main() {
	addr := flag.String("addr", ":8092", "address to listen on")
	repo := flag.String("repo", "jingles-e2e/sim", "the repo it serves, owner/name")
	owner := flag.String("owner", "jingles-e2e", "my login: the author of the writes it takes")
	remotes := flag.String("remotes", "", "directory for the repo's bare git repo, made if missing; empty serves no git")
	seed := flag.String("seed", "", "a JSON githubtest.Seed of the PRs and issues to start with")
	flag.Parse()

	if *remotes != "" {
		if _, err := os.Stat(filepath.Join(*remotes, *repo+".git", "HEAD")); err != nil {
			githubtest.InitRepo(*remotes, *repo)
		}
	}
	fake := githubtest.New(githubtest.Options{Repo: *repo, Owner: *owner, Remotes: *remotes})
	if *seed != "" {
		b, err := os.ReadFile(*seed)
		if err != nil {
			log.Fatal(err)
		}
		if _, err := apply(fake, b); err != nil {
			log.Fatalf("%s: %v", *seed, err)
		}
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /_fake/calls", func(w http.ResponseWriter, _ *http.Request) {
		calls := fake.Calls()
		if calls == nil {
			calls = []githubtest.Call{}
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(calls)
	})
	mux.HandleFunc("POST /_fake/seed", func(w http.ResponseWriter, r *http.Request) {
		var b json.RawMessage
		if err := json.NewDecoder(r.Body).Decode(&b); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		numbers, err := apply(fake, b)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string][]int{"numbers": numbers})
	})
	mux.Handle("/", fake)
	log.Printf("fakegithub serving %s on %s", *repo, *addr)
	log.Fatal(http.ListenAndServe(*addr, mux))
}

func apply(fake *githubtest.Fake, b []byte) ([]int, error) {
	var s githubtest.Seed
	if err := json.Unmarshal(b, &s); err != nil {
		return nil, err
	}
	return fake.Apply(s)
}
