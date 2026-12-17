//go:build embedassets

package api

import (
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRegisterUIAssets(t *testing.T) {
	for _, tc := range []struct {
		mode                    AdminServerMode
		mainStatus, adminStatus int
	}{
		{AdminServerDisabled, http.StatusOK, http.StatusNotFound},
		{AdminServerAdditional, http.StatusOK, http.StatusOK},
		{AdminServerExclusive, http.StatusNotFound, http.StatusOK},
	} {
		t.Run(string(tc.mode), func(t *testing.T) {
			a, mainRouter, adminRouter := newTestAPIWithMode(t, tc.mode)
			require.NoError(t, a.RegisterAPI(nil))

			for _, path := range []string{"/admin-assets/admin.js", "/admin-assets/admin.css"} {
				assert.Equal(t, tc.mainStatus, probe(t, mainRouter, path), path)
				assert.Equal(t, tc.adminStatus, probe(t, adminRouter, path), path)
			}
			for _, path := range []string{"/favicon.svg", "/icons/logo.svg", "/public/icons/logo.svg"} {
				assert.Equal(t, http.StatusOK, probe(t, mainRouter, path), path)
				assert.Equal(t, http.StatusNotFound, probe(t, adminRouter, path), path)
			}
			for _, path := range []string{"/assets/admin.js", "/public/admin/admin.js", "/public/admin-assets/admin.js"} {
				assert.Equal(t, http.StatusNotFound, probe(t, mainRouter, path), path)
			}
		})
	}
}
