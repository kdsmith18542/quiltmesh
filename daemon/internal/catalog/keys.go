package catalog

import "github.com/kdsmith18542/quiltmesh/daemon/internal/provenance"

// PinnedKeys are the project catalogue public keys: one in use and one spare
// kept offline, both different from the update key. Empty until real keys are
// built in at release; when empty, saved signed lists and fetching are off and
// only the built-in list is used.
var PinnedKeys = []provenance.SignerKeys{}
