//go:build embedpages

package panel

import (
	"embed"
	"io/fs"
)

// The page is built from web by nix/pages.nix. In a checkout, `nix run
// .#pages` puts it into html for `-tags embedpages` builds.
//
//go:embed html/panel.html html/panel.js html/panel.css
var embeddedRaw embed.FS

var embeddedFiles = mustSub(embeddedRaw, "html")

func mustSub(fsys fs.FS, dir string) fs.FS {
	sub, err := fs.Sub(fsys, dir)
	if err != nil {
		panic(err)
	}
	return sub
}
