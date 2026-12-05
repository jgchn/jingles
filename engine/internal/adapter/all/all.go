// Package all links every compiled-in adapter into the registry. A new adapter
// is an image change: it is added here.
package all

import (
	_ "github.com/jgchn/jingles/engine/internal/adapter/github"
	_ "github.com/jgchn/jingles/engine/internal/adapter/jingles"
	_ "github.com/jgchn/jingles/engine/internal/adapter/schedule"
	_ "github.com/jgchn/jingles/engine/internal/adapter/slack"
)
