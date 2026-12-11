// Package web embeds the admin UI (plain HTML/CSS/JS, no build step).
package web

import (
	"embed"
	"io/fs"
)

//go:embed ui skill
var files embed.FS

// FS returns the UI files rooted at ui/.
func FS() fs.FS {
	sub, err := fs.Sub(files, "ui")
	if err != nil {
		panic(err)
	}
	return sub
}

// SkillFS returns the agent skill templates rooted at skill/.
func SkillFS() fs.FS {
	sub, err := fs.Sub(files, "skill")
	if err != nil {
		panic(err)
	}
	return sub
}
