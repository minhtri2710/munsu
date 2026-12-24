package web

import (
	"bytes"
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io/fs"
	"mime"
	"net/http"
	"path"
	"slices"
	"sync"
	"time"
)

//go:embed static
var static embed.FS

type asset struct {
	data  []byte
	ctype string
}

// bundle is every embedded asset under one hash, the first 16 hex digits of the SHA-256 of all
// their names and bytes. They share it so a module's relative import, such as "./lib.js", names
// the same build: the page's policy allows no import map.
type bundle struct {
	hash  string
	files map[string]asset
}

func (b bundle) url(name string) string { return "/static/" + b.hash + "/" + name }

var assets = sync.OnceValue(func() bundle {
	out := bundle{files: map[string]asset{}}
	sum := sha256.New()
	err := fs.WalkDir(static, "static", func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || p == "static/sw.js" {
			return err
		}
		data, err := static.ReadFile(p)
		if err != nil {
			return err
		}
		ctype := mime.TypeByExtension(path.Ext(p))
		if ctype == "" {
			ctype = "text/plain; charset=utf-8"
		}
		out.files[p[len("static/"):]] = asset{data, ctype}
		fmt.Fprintf(sum, "%s %d\n", p, len(data))
		sum.Write(data)
		return nil
	})
	if err != nil {
		panic("web: embedded assets do not read: " + err.Error())
	}
	out.hash = hex.EncodeToString(sum.Sum(nil))[:16]
	manifest := fmt.Sprintf(`{
  "name": "munsu workbench", "short_name": "munsu", "display": "standalone",
  "id": "/", "start_url": "/", "scope": "/", "theme_color": "#121214", "background_color": "#121214",
  "icons": [
    {"src": %q, "sizes": "192x192", "type": "image/png"},
    {"src": %q, "sizes": "512x512", "type": "image/png"}
  ]
}`, out.url("icon-192.png"), out.url("icon-512.png"))
	out.files["app.webmanifest"] = asset{[]byte(manifest), "application/manifest+json"}
	return out
})

// assetURL is name's content-addressed URL. Every name is a constant of the templates, so a
// missing one is a programming error.
func assetURL(name string) string {
	if _, ok := assets().files[name]; !ok {
		panic("web: no embedded asset " + name)
	}
	return assets().url(name)
}

// uiAssets are the workspace's own files with extension ext, sorted: each feature adds its own.
func uiAssets(ext string) []string {
	var out []string
	for name := range assets().files {
		if path.Dir(name) == "ui" && path.Ext(name) == ext {
			out = append(out, name)
		}
	}
	slices.Sort(out)
	return out
}

// Build a constant worker from this binary's public assets only. Updating an asset changes
// both the worker and the cache name; an old tab can keep using its own worker until closed.
//
//go:embed static/sw.js
var workerScript []byte

var worker = sync.OnceValue(func() []byte {
	var urls []string
	for name := range assets().files {
		if path.Ext(name) != "" {
			urls = append(urls, assets().url(name))
		}
	}
	slices.Sort(urls)
	data, _ := json.Marshal(urls)
	return fmt.Appendf(nil, `const paths = %s, version = "%x";`+"\n%s", data, sha256.Sum256(data), workerScript)
})

func serveWorker(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Content-Type", "text/javascript; charset=utf-8")
	_, _ = w.Write(worker())
}

// serveAsset serves an embedded file at the assets' hash for a year; any other hash is 404, so
// a cached URL never names other bytes.
func serveAsset(w http.ResponseWriter, r *http.Request) {
	a, ok := assets().files[r.PathValue("path")]
	if !ok || r.PathValue("hash") != assets().hash {
		http.NotFound(w, r)
		return
	}
	h := w.Header()
	h.Set("Cache-Control", "public, max-age=31536000, immutable")
	h.Set("Content-Type", a.ctype)
	h.Set("ETag", `"`+assets().hash+`"`)
	http.ServeContent(w, r, "", time.Time{}, bytes.NewReader(a.data))
}
