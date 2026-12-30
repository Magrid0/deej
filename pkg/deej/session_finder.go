package deej

// SessionFinder represents an entity that can find all current audio sessions
type SessionFinder interface {
	GetAllSessions() ([]Session, error)

	Release() error
}

// sessionChangeNotifier is implemented by session finders that can tell when
// audio sessions come and go. Bursts of changes may be reported just once, and
// this includes losing the connection to the audio server.
type sessionChangeNotifier interface {
	SessionChanges() <-chan struct{}
}
