//go:build darwin

package hardware

// macOS does not expose a simple per-connection metered flag to CLI tools;
// QUILTMESH_METERED=1 can be used on metered links.
func detectMetered() MeteredState { return MeteredNo }
