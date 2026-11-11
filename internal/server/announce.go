package server

import (
	"context"
	"log/slog"

	"github.com/tidecomb/tidecomb-server/internal/discovery"
)

// applyAnnounce starts or stops mDNS advertisement to match the deployment's
// ceiling (s.announce.Available) and the operator's stored announce_enabled
// choice. Called once at construction and again after every settings PATCH
// that touches announce_enabled, so the toggle takes effect without a
// restart — the same convention as log_level and metrics_enabled. Idempotent
// while already in the wanted, working state; a want-true call that finds no
// live responder always retries, whether that is because it was never tried
// or because the last attempt failed — see announceErr below.
//
// Failure to start is logged and non-fatal, matching the standalone
// startAdvertisement this replaced: mDNS is unavailable on plenty of
// legitimate networks (multicast-isolated APs, bridged containers, a port
// 5353 some other service already holds — Windows' own DNS Client service is
// a known example, untested here), and a server nobody can discover is still
// perfectly usable via a typed-in address. The failure is not silent,
// though: announceErr records it for GET /api/settings (announce_error), so
// Settings > Server can say "on, but not actually advertising" rather than
// implying success it has no evidence for. Without this, announce_enabled
// true and announce_available true would look identical whether or not
// discovery.Advertise ever actually succeeded.
func (s *Server) applyAnnounce(ctx context.Context) {
	s.announceMu.Lock()
	defer s.announceMu.Unlock()

	want := s.announce.Available && s.store.AnnounceEnabled(ctx)
	if !want {
		if s.announceCloser != nil {
			s.announceCloser.Close()
			s.announceCloser = nil
			slog.Info("local-network discovery withdrawn")
		}
		s.announceErr = nil
		return
	}
	if s.announceCloser != nil {
		return // already advertising
	}

	closer, err := discovery.Advertise(discovery.Options{
		Instance: s.announce.Instance,
		Host:     s.announce.Host,
		Port:     s.announce.Port,
		TXT:      s.announce.TXT,
	})
	if err != nil {
		slog.Warn("local-network discovery unavailable", "err", err)
		s.announceErr = err
		return
	}
	s.announceCloser = closer
	s.announceErr = nil
	slog.Info("advertising on the local network",
		"instance", s.announce.Instance, "service", discovery.ServiceType)
}

// announceStatus reports whether the responder is actually running right now
// and the message from its last failed start attempt, if any — the live
// counterpart to the deployment-decided AnnounceEnabled/AnnounceAvailable
// fields, read under the same lock applyAnnounce writes under.
func (s *Server) announceStatus() (active bool, errMsg string) {
	s.announceMu.Lock()
	defer s.announceMu.Unlock()
	if s.announceErr != nil {
		errMsg = s.announceErr.Error()
	}
	return s.announceCloser != nil, errMsg
}
