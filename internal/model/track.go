// Package model defines the shared Track type used by the local library
// and the online sources. Keeping it in a tiny standalone package avoids
// a dependency direction problem: neither internal/library nor
// internal/source should depend on the other, yet both speak the same
// Track shape (see plan Task 10).
package model

// Track describes one playable song, either a local file (library scan)
// or an online search result (netease source).
//
// Fields are populated differently per origin:
//   - local:  Path/Ext/SizeBytes/NeedsTranscode are set; ID is a stable
//     hash of the file path; StreamURL resolves to /audio/<filename>.
//   - online: only ID/Title/Artist (+ Source) are meaningful; Path is empty.
type Track struct {
	// ID is a stable identifier: path hash for local tracks, song id
	// string for online tracks.
	ID string
	// Title is the song title (ID3/FLAC tag when available, else filename).
	Title string
	// Artist is the artist name, possibly a joined list for online results.
	Artist string
	// Path is the absolute file path (local tracks only).
	Path string
	// Ext is the lowercase file extension WITHOUT the dot ("mp3", "flac"...).
	Ext string
	// SizeBytes is the file size (local tracks only).
	SizeBytes int64
	// NeedsTranscode marks formats the speaker cannot play directly
	// (flac/wav in v1; actual transcoding is out of scope for v1).
	NeedsTranscode bool
	// Source names the origin ("local" or "netease").
	Source string
}
