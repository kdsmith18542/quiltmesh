package api

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/sharedrequester"
)

func TestSharedRequestDeadlineTooShortIsExplained(t *testing.T) {
	rec := httptest.NewRecorder()
	writeSharedRequestError(rec, fmt.Errorf("wrapped: %w", sharedrequester.ErrDeadlineTooShort))
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "deadlineMs") {
		t.Fatalf("status %d body %q: want 400 naming deadlineMs", rec.Code, rec.Body.String())
	}
}
