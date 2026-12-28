package api

import (
	"errors"
	"net/http"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/catalog"
)

func (s *Server) handleCatalogRefresh(w http.ResponseWriter, r *http.Request) {
	if s.refreshCatalog == nil {
		writeError(w, http.StatusNotFound, "catalogue refresh not configured")
		return
	}
	res, err := s.refreshCatalog(r.Context())
	if err != nil {
		if errors.Is(err, catalog.ErrCatalogueDisabled) {
			writeJSON(w, http.StatusOK, map[string]any{"updated": false, "disabled": true})
			return
		}
		writeError(w, http.StatusBadGateway, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, res)
}
