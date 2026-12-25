package rolecert

import _ "embed"

// projectRoots holds the project's public operator keys, used to check that a
// server claiming to be project-run is.
//
//go:embed project-roots.json
var projectRoots []byte

// ProjectVerifier checks other nodes' role certificates against the project's
// built-in public keys. It carries no certificate of its own.
func ProjectVerifier() (*RouteVerifier, error) {
	roots, err := ParseRoots(projectRoots)
	if err != nil {
		return nil, err
	}
	return NewRouteVerifier(roots, nil, nil)
}
