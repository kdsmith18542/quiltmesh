package api

import "time"

// HelpStatus is what a Shared mode donor is doing.
type HelpStatus struct {
	// State is off, waiting, fetching, helping, paused, too_small, no_disk,
	// unsupported or unseen.
	State        string `json:"state"`
	Model        string `json:"model,omitempty"`
	LayerStart   int    `json:"layerStart,omitempty"`
	LayerEnd     int    `json:"layerEnd,omitempty"`
	Bytes        uint64 `json:"bytes,omitempty"`
	FetchedBytes uint64 `json:"fetchedBytes,omitempty"`
	// Reason is idle, battery, metered, tracker or refused.
	Reason string     `json:"reason,omitempty"`
	SeenAt *time.Time `json:"seenAt,omitempty"`
}
