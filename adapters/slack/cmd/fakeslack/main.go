// Command fakeslack serves the fake Slack (slacktest) for the end-to-end job:
// webhook posts at any path, and GET /_fake/posts lists them as JSON. The
// Slack adapter reaches it with slack.EnvURL set to this server's URL.
package main

import (
	"encoding/json"
	"flag"
	"log"
	"net/http"

	"github.com/jgchn/jingles/adapters/slack/slacktest"
)

func main() {
	addr := flag.String("addr", ":8091", "address to listen on")
	flag.Parse()
	fake := &slacktest.Fake{}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /_fake/posts", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		posts := fake.Posts()
		if posts == nil {
			posts = []slacktest.Post{}
		}
		json.NewEncoder(w).Encode(posts)
	})
	mux.Handle("/", fake)
	log.Printf("fakeslack listening on %s", *addr)
	log.Fatal(http.ListenAndServe(*addr, mux))
}
