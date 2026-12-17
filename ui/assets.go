//go:build !embedassets
// +build !embedassets

package ui

import (
	"net/http"

	httputil "github.com/grafana/pyroscope/v2/pkg/util/http"
)

var AssetsEmbedded = false

func Assets() (http.FileSystem, error) {
	return http.Dir("./ui/dist/reader"), nil
}

func AdminAssets() (http.FileSystem, error) {
	return http.Dir("./ui/dist/admin"), nil
}

func NewIndexHandler(_ string) (http.HandlerFunc, error) {
	return func(w http.ResponseWriter, r *http.Request) {
		_, err := w.Write([]byte("This route is not available in dev mode."))
		if err != nil {
			httputil.Error(w, err)
		}
	}, nil
}
