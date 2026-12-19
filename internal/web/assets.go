package web

import (
	"bytes"
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"io/fs"
	"mime"
	"net/http"
	"path"
	"sync"
	"time"
)

//go:embed static
var static embed.FS

type asset struct {
	data  []byte
	hash  string // first 16 hex digits of the SHA-256
	ctype string
}

// assets is every embedded file under static/, keyed by its path below static/.
var assets = sync.OnceValue(func() map[string]asset {
	out := map[string]asset{}
	err := fs.WalkDir(static, "static", func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		data, err := static.ReadFile(p)
		if err != nil {
			return err
		}
		sum := sha256.Sum256(data)
		ctype := mime.TypeByExtension(path.Ext(p))
		if ctype == "" {
			ctype = "text/plain; charset=utf-8"
		}
		out[p[len("static/"):]] = asset{data, hex.EncodeToString(sum[:])[:16], ctype}
		return nil
	})
	if err != nil {
		panic("web: embedded assets do not read: " + err.Error())
	}
	return out
})

// assetURL is name's content-addressed URL. Every name is a constant of the templates, so a
// missing one is a programming error.
func assetURL(name string) string {
	a, ok := assets()[name]
	if !ok {
		panic("web: no embedded asset " + name)
	}
	return "/static/" + a.hash + "/" + name
}

// serveAsset serves an embedded file at its content hash for a year; any other hash is 404, so
// a cached URL never names other bytes.
func serveAsset(w http.ResponseWriter, r *http.Request) {
	a, ok := assets()[r.PathValue("path")]
	if !ok || r.PathValue("hash") != a.hash {
		http.NotFound(w, r)
		return
	}
	h := w.Header()
	h.Set("Cache-Control", "public, max-age=31536000, immutable")
	h.Set("Content-Type", a.ctype)
	h.Set("ETag", `"`+a.hash+`"`)
	http.ServeContent(w, r, "", time.Time{}, bytes.NewReader(a.data))
}
