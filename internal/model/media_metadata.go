package model

// MediaMetadata is something a client looked up online about a movie or show,
// such as its TMDB entry, kept so the other clients needn't look it up again.
//
// The server never reads Payload. Clients put their format's version in Kind,
// so clients with different formats don't get in each other's way.
type MediaMetadata struct {
	// ID is a hash of Kind, Language and Key. Databases compare long or accented
	// keys differently; they all agree on a hash.
	ID       string `gorm:"primaryKey;size:64"`
	Kind     string `gorm:"size:32"`
	Language string `gorm:"size:16"`
	Key      string `gorm:"type:text"`
	// Revision changes with every save. It's the time of the save, in
	// microseconds since 1970.
	Revision int64
	Payload  string
}
