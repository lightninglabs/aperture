package auth

import "sync"

// sessionRequests counts the charged requests of each session that are still
// being served, so that a close can wait for them to settle before it computes
// the refund. A settlement that lands after the close is lost, because the
// session store only settles open sessions.
//
// The count lives in memory, so it only covers requests this process serves.
type sessionRequests struct {
	mu       sync.Mutex
	sessions map[string]*sessionInFlight
}

// sessionInFlight is the in-flight state of one session.
type sessionInFlight struct {
	// requests is the number of charged requests not yet settled.
	requests int

	// closing is set once a close of the session has started. No new
	// request is charged against the session after that.
	closing bool

	// stop is closed when a close starts, to end the session's requests.
	stop chan struct{}

	// drained is closed when the last request ends after a close started.
	drained chan struct{}
}

// newSessionRequests returns an empty set of session request counts.
func newSessionRequests() *sessionRequests {
	return &sessionRequests{
		sessions: make(map[string]*sessionInFlight),
	}
}

// get returns the in-flight state of a session, creating it if needed. The
// caller must hold the mutex.
func (s *sessionRequests) get(sessionID string) *sessionInFlight {
	session, ok := s.sessions[sessionID]
	if !ok {
		session = &sessionInFlight{
			stop:    make(chan struct{}),
			drained: make(chan struct{}),
		}
		s.sessions[sessionID] = session
	}

	return session
}

// begin counts a request about to be charged against a session. It reports
// false if a close of the session has started.
func (s *sessionRequests) begin(sessionID string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()

	session := s.get(sessionID)
	if session.closing {
		return false
	}
	session.requests++

	return true
}

// end reports that a counted request of a session has settled.
func (s *sessionRequests) end(sessionID string) {
	s.mu.Lock()
	defer s.mu.Unlock()

	session, ok := s.sessions[sessionID]
	if !ok || session.requests == 0 {
		return
	}

	session.requests--
	if session.requests > 0 {
		return
	}

	if session.closing {
		close(session.drained)

		return
	}

	delete(s.sessions, sessionID)
}

// stopped returns a channel that is closed when a close of the session starts.
func (s *sessionRequests) stopped(sessionID string) <-chan struct{} {
	s.mu.Lock()
	defer s.mu.Unlock()

	session, ok := s.sessions[sessionID]
	if !ok {
		// Nothing of this session is in flight, so the caller is not a
		// counted request. Its channel never closes.
		return nil
	}

	return session.stop
}

// startClose marks a session as closing and ends its requests. It returns a
// channel that is closed once none of them is in flight. It reports false if
// another close of the session is under way, since only one close can own the
// session's requests.
func (s *sessionRequests) startClose(
	sessionID string) (<-chan struct{}, bool) {

	s.mu.Lock()
	defer s.mu.Unlock()

	session := s.get(sessionID)
	if session.closing {
		return nil, false
	}

	session.closing = true
	close(session.stop)

	if session.requests == 0 {
		close(session.drained)
	}

	return session.drained, true
}

// finishClose ends the close of a session. Once the session is closed it is
// forgotten. If the close failed, the session takes requests again, and those
// still counted stay counted, so each one that ends later is taken off the
// count it was added to.
func (s *sessionRequests) finishClose(sessionID string, closed bool) {
	s.mu.Lock()
	defer s.mu.Unlock()

	session, ok := s.sessions[sessionID]
	if !ok {
		return
	}

	if closed || session.requests == 0 {
		delete(s.sessions, sessionID)

		return
	}

	session.closing = false
	session.stop = make(chan struct{})
	session.drained = make(chan struct{})
}
