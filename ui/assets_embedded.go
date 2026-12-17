//go:build embedassets
// +build embedassets

package ui

import (
	"embed"
	"fmt"
	"io/fs"
	"net/http"
	"path/filepath"
)

var AssetsEmbedded = true

//go:embed dist
var assets embed.FS

func Assets() (http.FileSystem, error) {
	return assetDir("dist/reader")
}

func AdminAssets() (http.FileSystem, error) {
	return assetDir("dist/admin")
}

func assetDir(path string) (http.FileSystem, error) {
	fsys, err := fs.Sub(assets, path)

	if err != nil {
		return nil, err
	}

	return http.FS(fsys), nil
}

// NewIndexHandler parses and executes the vite-built index.html
// Then returns a handler that serves that templated file
func NewIndexHandler(basePath string) (http.HandlerFunc, error) {
	indexPath := filepath.Join("dist", "reader", "index.html")
	p, err := assets.ReadFile(indexPath)
	if err != nil {
		return nil, err
	}

	buf, err := ExecuteTemplate(p, Params{
		BasePath: basePath,
	})
	if err != nil {
		return nil, fmt.Errorf("could not execute template: %v", err)
	}

	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Add("Content-Type", "text/html")
		_, err := w.Write(buf)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
		}
	}, nil
}
