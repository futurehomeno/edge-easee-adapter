package db

import (
	"sort"
	"strconv"
	"sync"
	"time"

	"github.com/futurehomeno/cliffhanger/database"
	"github.com/pkg/errors"
	log "github.com/sirupsen/logrus"

	"github.com/futurehomeno/edge-easee-adapter/internal/model"
)

const (
	bucketNamePrefix    = "charging-sessions:"
	userStopBucket      = "user-stop"
	userStopActedBucket = "user-stop-acted"
)

// UserStop is the user's stop of a charger. At is the hub time of the stop, kept only to mark it: the hub clock can
// run minutes off Easee's, so it is never compared with an observation.
type UserStop struct {
	At time.Time
	// Acted: a stopped charger state was seen after the stop, so a change into charging is the user's resume.
	Acted bool
}

func (s UserStop) On() bool { return !s.At.IsZero() }

// ChargingSessionStorage stores charging sessions per charger.
type ChargingSessionStorage interface {
	Start() error
	Stop() error
	Reset() error

	RegisterSessionStart(chargerID string, session model.StartChargingSession) error
	RegisterSessionStop(chargerID string, session model.StopChargingSession) error
	// LatestSessionsByChargerID returns the latest and the previous session.
	LatestSessionsByChargerID(chargerID string) (ChargingSessions, error)
	// SetUserStop records the user's stop; a zero one clears it.
	SetUserStop(chargerID string, stop UserStop) error
	UserStop(chargerID string) (UserStop, error)
	// ActUserStop marks that Easee has acted on the user's stop.
	ActUserStop(chargerID string) error
	// EndUserStop clears the user's stop made at, when the car was unplugged or Easee has acted on it: a later stop
	// holds.
	EndUserStop(chargerID string, at time.Time, unplugged bool) error
}

type sessionStorage struct {
	db database.Database
	// userStop makes EndUserStop's read and clear one step against a stop made meanwhile.
	userStop sync.Mutex
}

func NewSessionStorage(db database.Database) ChargingSessionStorage {
	return &sessionStorage{db: db}
}

func (s *sessionStorage) Start() error {
	return s.db.Start()
}

func (s *sessionStorage) Stop() error {
	return s.db.Stop()
}

func (s *sessionStorage) Reset() error {
	return s.db.Reset()
}

func (s *sessionStorage) RegisterSessionStart(chargerID string, session model.StartChargingSession) error {
	bucket := s.bucketName(chargerID)

	// Easee replays the latest session's stop and then its start on every signalR connect;
	// rewriting the stored session would drop its stop time and energy.
	stored, err := s.db.Get(bucket, idString(session.ID), &ChargingSession{})
	if err != nil {
		return errors.Wrap(err, "register start session: can't check stored session")
	}

	if stored {
		return nil
	}

	sessions, err := s.LatestSessionsByChargerID(chargerID)
	if err != nil {
		return errors.Wrap(err, "register start session: can't get last charging session")
	}

	latest := sessions.Latest()

	if latest != nil && latest.Stop.IsZero() {
		latest.Stop = session.Start

		err = s.db.Set(bucket, idString(latest.ID), latest)
		if err != nil {
			return errors.Wrap(err, "register start session: can't update previous charging session")
		}
	}

	return s.db.Set(bucket, idString(session.ID), ChargingSession{
		ID:    session.ID,
		Start: session.Start,
	})
}

func (s *sessionStorage) RegisterSessionStop(chargerID string, session model.StopChargingSession) error {
	return s.db.Set(s.bucketName(chargerID), idString(session.ID), ChargingSession{
		ID:     session.ID,
		Start:  session.Start,
		Stop:   session.Stop,
		Energy: session.Energy,
	})
}

func (s *sessionStorage) LatestSessionsByChargerID(chargerID string) (ChargingSessions, error) {
	bucket := s.bucketName(chargerID)

	stringKeys, err := s.db.Keys(bucket)
	if err != nil {
		return nil, err
	}

	keys := make([]int64, 0, len(stringKeys))

	for _, k := range stringKeys {
		key, err := strconv.ParseInt(k, 10, 64)
		if err != nil {
			log.Errorf("session storage: skipping unparsable session key %q in bucket %s: %v", k, bucket, err)

			continue
		}

		keys = append(keys, key)
	}

	// Session IDs, newest first.
	sort.Slice(keys, func(i, j int) bool {
		return keys[i] > keys[j]
	})

	sessions := make(ChargingSessions, 0, 2) // latest and previous

	for _, k := range keys {
		var session *ChargingSession

		ok, err := s.db.Get(bucket, strconv.FormatInt(k, 10), &session)
		if err != nil {
			return nil, err
		}

		// Keys() and Get() are separate transactions, so a session deleted in between is
		// simply gone - not an error, and no reason to discard the ones already collected.
		if !ok {
			continue
		}

		sessions = append(sessions, session)

		if len(sessions) == 2 {
			break
		}
	}

	return sessions, nil
}

func (s *sessionStorage) SetUserStop(chargerID string, stop UserStop) error {
	s.userStop.Lock()
	defer s.userStop.Unlock()

	return s.setUserStop(chargerID, stop)
}

// The stop keeps the bucket of 3.4.2-3.4.4, which held only its time.
func (s *sessionStorage) setUserStop(chargerID string, stop UserStop) error {
	if err := s.db.Set(userStopActedBucket, chargerID, stop.Acted); err != nil {
		return err
	}

	return s.db.Set(userStopBucket, chargerID, stop.At)
}

func (s *sessionStorage) UserStop(chargerID string) (UserStop, error) {
	var stop UserStop

	if _, err := s.db.Get(userStopBucket, chargerID, &stop.At); err != nil {
		return stop, err
	}

	_, err := s.db.Get(userStopActedBucket, chargerID, &stop.Acted)

	return stop, err
}

func (s *sessionStorage) ActUserStop(chargerID string) error {
	s.userStop.Lock()
	defer s.userStop.Unlock()

	stop, err := s.UserStop(chargerID)
	if err != nil || !stop.On() || stop.Acted {
		return err
	}

	stop.Acted = true

	return s.setUserStop(chargerID, stop)
}

func (s *sessionStorage) EndUserStop(chargerID string, at time.Time, unplugged bool) error {
	s.userStop.Lock()
	defer s.userStop.Unlock()

	stop, err := s.UserStop(chargerID)
	if err != nil || !stop.On() || !stop.At.Equal(at) || (!unplugged && !stop.Acted) {
		return err
	}

	return s.setUserStop(chargerID, UserStop{})
}

func (s *sessionStorage) bucketName(chargerID string) string {
	return bucketNamePrefix + chargerID
}

type ChargingSession struct {
	ID     int64     `json:"id"`
	Start  time.Time `json:"start"`
	Stop   time.Time `json:"stop"`
	Energy float64   `json:"energy"`
}

func idString(id int64) string {
	return strconv.FormatInt(id, 10)
}

type ChargingSessions []*ChargingSession

func (c ChargingSessions) Latest() *ChargingSession {
	if len(c) < 1 {
		return nil
	}

	return c[0]
}

func (c ChargingSessions) Previous() *ChargingSession {
	if len(c) < 2 {
		return nil
	}

	return c[1]
}
