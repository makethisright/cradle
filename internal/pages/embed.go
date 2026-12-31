//go:build embedpages

package pages

import (
	"embed"
	"io/fs"
)

// The pages are built from web by nix/pages.nix. In a checkout, `nix run
// .#pages` puts them into html for `-tags embedpages` builds.
//
//go:embed html/login.html html/unavailable.html html/requests.html html/splash.html
var embeddedRaw embed.FS

const embedded = true

func init() {
	sub, err := fs.Sub(embeddedRaw, "html")
	if err != nil {
		panic(err)
	}
	if err := LoadFS(sub); err != nil {
		panic(err)
	}
	defaultLogin, defaultUnavailable, defaultRequests, defaultSplash = Login, Unavailable, Requests, Splash
}
