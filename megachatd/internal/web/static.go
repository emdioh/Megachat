package web

import (
	"embed"
	"io/fs"
)

//go:embed static
var embeddedStatic embed.FS

// EmbeddedStaticFS returns the web SPA bundled into the megachatd binary.
func EmbeddedStaticFS() fs.FS {
	sub, err := fs.Sub(embeddedStatic, "static")
	if err != nil {
		panic(err)
	}
	return sub
}
