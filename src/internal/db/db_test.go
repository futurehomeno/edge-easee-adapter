package db_test

import (
	"testing"
	"time"

	"github.com/futurehomeno/cliffhanger/database"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/stretchr/testify/suite"

	"github.com/futurehomeno/edge-easee-adapter/internal/db"
	"github.com/futurehomeno/edge-easee-adapter/internal/model"
)

type SessionStorageSuite struct {
	suite.Suite

	chargerID string

	db      database.Database
	storage db.ChargingSessionStorage
}

func TestSessionStorageSuite(t *testing.T) { //nolint:paralleltest
	suite.Run(t, new(SessionStorageSuite))
}

func (suite *SessionStorageSuite) SetupSuite() {
	suite.chargerID = "XX12345"
}

func (suite *SessionStorageSuite) SetupTest() {
	fileDB, err := database.NewDatabase(suite.T().TempDir())
	suite.Require().NoError(err)

	suite.db = fileDB
	suite.storage = db.NewSessionStorage(fileDB)
}

// Regression: Easee session IDs can exceed the 32-bit range. The release builds for
// armhf (GOARCH=arm), where a narrowed int would overflow on JSON unmarshal and on the
// bbolt key round-trip. Large IDs must survive intact.
func (suite *SessionStorageSuite) TestRegister_LargeSessionID() {
	const largeID int64 = 5_000_000_000 // > math.MaxInt32

	startTime := time.Date(2026, time.January, 1, 12, 0, 0, 0, time.UTC)

	err := suite.storage.RegisterSessionStart(suite.chargerID, model.StartChargingSession{
		ID:         largeID,
		Start:      startTime,
		MeterValue: 10,
	})
	suite.Require().NoError(err)

	got, err := suite.storage.LatestSessionsByChargerID(suite.chargerID)
	suite.Require().NoError(err)
	suite.Require().NotEmpty(got)
	suite.Equal(largeID, got.Latest().ID)
}

func (suite *SessionStorageSuite) TestUserStop_RoundTrip() {
	stop, err := suite.storage.UserStop(suite.chargerID)
	suite.Require().NoError(err)
	suite.False(stop.On())

	set := db.UserStop{At: time.Date(2026, time.November, 23, 1, 0, 0, 0, time.UTC), Acted: true}
	suite.Require().NoError(suite.storage.SetUserStop(suite.chargerID, set))

	stop, err = suite.storage.UserStop(suite.chargerID)
	suite.Require().NoError(err)
	suite.True(set.At.Equal(stop.At))
	suite.True(stop.Acted)

	sessions, err := suite.storage.LatestSessionsByChargerID(suite.chargerID)
	suite.Require().NoError(err)
	suite.Empty(sessions)

	suite.Require().NoError(suite.storage.SetUserStop(suite.chargerID, db.UserStop{}))

	stop, err = suite.storage.UserStop(suite.chargerID)
	suite.Require().NoError(err)
	suite.Equal(db.UserStop{}, stop)
}

func (suite *SessionStorageSuite) TestEndUserStop_ChargingEndsOnlyAnActedStop() {
	at := time.Now()
	suite.Require().NoError(suite.storage.SetUserStop(suite.chargerID, db.UserStop{At: at}))

	suite.Require().NoError(suite.storage.EndUserStop(suite.chargerID, at, false))
	stop, err := suite.storage.UserStop(suite.chargerID)
	suite.Require().NoError(err)
	suite.True(stop.On())

	suite.Require().NoError(suite.storage.ActUserStop(suite.chargerID))
	suite.Require().NoError(suite.storage.EndUserStop(suite.chargerID, at, false))
	stop, err = suite.storage.UserStop(suite.chargerID)
	suite.Require().NoError(err)
	suite.False(stop.On())
}

func (suite *SessionStorageSuite) TestEndUserStop_UnpluggedEndsAnyStop() {
	at := time.Now()
	suite.Require().NoError(suite.storage.SetUserStop(suite.chargerID, db.UserStop{At: at}))

	suite.Require().NoError(suite.storage.EndUserStop(suite.chargerID, at, true))
	stop, err := suite.storage.UserStop(suite.chargerID)
	suite.Require().NoError(err)
	suite.False(stop.On())
}

func (suite *SessionStorageSuite) TestActUserStop_WithoutAStopMarksNothing() {
	suite.Require().NoError(suite.storage.ActUserStop(suite.chargerID))
	suite.Require().NoError(suite.storage.SetUserStop(suite.chargerID, db.UserStop{At: time.Now()}))

	stop, err := suite.storage.UserStop(suite.chargerID)
	suite.Require().NoError(err)
	suite.False(stop.Acted)
}

// 3.4.2-3.4.4 stored the stop as a bare time.
func (suite *SessionStorageSuite) TestUserStop_LoadsAStopStoredByAnOlderVersion() {
	at := time.Date(2026, time.November, 23, 1, 0, 0, 0, time.UTC)
	suite.Require().NoError(suite.db.Set("user-stop", suite.chargerID, at))

	stop, err := suite.storage.UserStop(suite.chargerID)
	suite.Require().NoError(err)
	suite.True(at.Equal(stop.At))
	suite.False(stop.Acted)
}

// A stop made while an older one is being ended must hold.
func (suite *SessionStorageSuite) TestEndUserStop_KeepsAStopMadeMeanwhile() {
	for i := range 200 {
		older := db.UserStop{At: time.Now(), Acted: true}
		suite.Require().NoError(suite.storage.SetUserStop(suite.chargerID, older))

		newer := db.UserStop{At: older.At.Add(time.Duration(i+1) * time.Second), Acted: i%2 == 0}
		done := make(chan error, 1)

		go func() { done <- suite.storage.SetUserStop(suite.chargerID, newer) }()

		suite.Require().NoError(suite.storage.EndUserStop(suite.chargerID, older.At, i%4 < 2))
		suite.Require().NoError(<-done)

		stop, err := suite.storage.UserStop(suite.chargerID)
		suite.Require().NoError(err)
		suite.Require().True(newer.At.Equal(stop.At), "round %d: the newer stop was lost", i)
		suite.Require().Equal(newer.Acted, stop.Acted, "round %d", i)
	}
}

func (suite *SessionStorageSuite) TestRegister_StartAndStopSession() {
	startTime := time.Date(1997, time.February, 17, 18, 0, 0, 0, time.UTC)
	stopTime := startTime.Add(time.Hour)

	err := suite.storage.RegisterSessionStart(suite.chargerID, model.StartChargingSession{
		ID:         1,
		Start:      startTime,
		MeterValue: 10,
	})
	suite.NoError(err)

	got, err := suite.storage.LatestSessionsByChargerID(suite.chargerID)
	suite.NoError(err)

	suite.NotEmpty(got)
	suite.Equal(&db.ChargingSession{
		ID:    1,
		Start: startTime,
	}, got.Latest())

	err = suite.storage.RegisterSessionStop(suite.chargerID, model.StopChargingSession{
		ID:              1,
		Start:           startTime,
		Stop:            stopTime,
		MeterValueStart: 10,
		MeterValueStop:  20,
		Energy:          10,
	})
	suite.NoError(err)

	got, err = suite.storage.LatestSessionsByChargerID(suite.chargerID)
	suite.NoError(err)

	suite.NotEmpty(got)
	suite.Equal(&db.ChargingSession{
		ID:     1,
		Start:  startTime,
		Stop:   stopTime,
		Energy: 10,
	}, got.Latest())

	suite.Nil(got.Previous())
}

func (suite *SessionStorageSuite) TestRegister_TwoConsecutiveSessionStarts() {
	startTime1 := time.Date(1997, time.February, 17, 18, 0, 0, 0, time.UTC)
	startTime2 := startTime1.Add(time.Hour)

	err := suite.storage.RegisterSessionStart(suite.chargerID, model.StartChargingSession{
		ID:         1,
		Start:      startTime1,
		MeterValue: 10,
	})
	suite.NoError(err)

	got, err := suite.storage.LatestSessionsByChargerID(suite.chargerID)
	suite.NoError(err)

	suite.NotEmpty(got)
	suite.Equal(&db.ChargingSession{
		ID:    1,
		Start: startTime1,
	}, got.Latest())

	err = suite.storage.RegisterSessionStart(suite.chargerID, model.StartChargingSession{
		ID:         2,
		Start:      startTime2,
		MeterValue: 10,
	})
	suite.NoError(err)

	got, err = suite.storage.LatestSessionsByChargerID(suite.chargerID)
	suite.NoError(err)

	suite.NotEmpty(got)
	suite.Equal(&db.ChargingSession{
		ID:    1,
		Start: startTime1,
		Stop:  startTime2, // Start time of a new session is treated as a stop time of the previous session.
	}, got.Previous())

	suite.Equal(&db.ChargingSession{
		ID:    2,
		Start: startTime2,
	}, got.Latest())
}

func (suite *SessionStorageSuite) TestRegister_TwoConsecutiveSessionStops() {
	timeStart := time.Date(1997, time.February, 17, 18, 0, 0, 0, time.UTC)
	timeStop := timeStart.Add(time.Hour)

	err := suite.storage.RegisterSessionStop(suite.chargerID, model.StopChargingSession{
		ID:              1,
		Energy:          10,
		MeterValueStart: 10,
		MeterValueStop:  20,
		Start:           timeStart,
		Stop:            timeStop,
	})
	suite.NoError(err)

	got, err := suite.storage.LatestSessionsByChargerID(suite.chargerID)
	suite.NoError(err)

	suite.NotEmpty(got)
	suite.Equal(&db.ChargingSession{
		ID:     1,
		Start:  timeStart,
		Stop:   timeStop,
		Energy: 10,
	}, got.Latest())

	err = suite.storage.RegisterSessionStop(suite.chargerID, model.StopChargingSession{
		ID:              2,
		Energy:          5,
		MeterValueStart: 20,
		MeterValueStop:  25,
		Start:           timeStart.Add(2 * time.Hour),
		Stop:            timeStop.Add(2 * time.Hour),
	})
	suite.NoError(err)

	got, err = suite.storage.LatestSessionsByChargerID(suite.chargerID)
	suite.NoError(err)

	suite.NotEmpty(got)
	suite.Equal(&db.ChargingSession{
		ID:     1,
		Start:  timeStart,
		Stop:   timeStop,
		Energy: 10,
	}, got.Previous())

	suite.Equal(&db.ChargingSession{
		ID:     2,
		Start:  timeStart.Add(2 * time.Hour),
		Stop:   timeStop.Add(2 * time.Hour),
		Energy: 5,
	}, got.Latest())
}

// Easee replays the latest session on every signalR connect, stop first and then start.
func (suite *SessionStorageSuite) TestRegister_StartReplayedAfterStop() {
	startTime := time.Date(2026, time.October, 14, 18, 13, 49, 0, time.UTC)
	stopTime := time.Date(2026, time.October, 15, 15, 40, 49, 0, time.UTC)

	err := suite.storage.RegisterSessionStop(suite.chargerID, model.StopChargingSession{
		ID:     244,
		Start:  startTime,
		Stop:   stopTime,
		Energy: 55.227043,
	})
	suite.Require().NoError(err)

	err = suite.storage.RegisterSessionStart(suite.chargerID, model.StartChargingSession{
		ID:         244,
		Start:      startTime,
		MeterValue: 6463.05644,
	})
	suite.Require().NoError(err)

	got, err := suite.storage.LatestSessionsByChargerID(suite.chargerID)
	suite.Require().NoError(err)
	suite.Equal(&db.ChargingSession{
		ID:     244,
		Start:  startTime,
		Stop:   stopTime,
		Energy: 55.227043,
	}, got.Latest())
	suite.Nil(got.Previous())
}

func (suite *SessionStorageSuite) TestRegister_OlderStartReplayed() {
	start244 := time.Date(2026, time.October, 14, 18, 13, 49, 0, time.UTC)
	stop244 := time.Date(2026, time.October, 15, 15, 40, 49, 0, time.UTC)
	start245 := time.Date(2026, time.October, 16, 8, 0, 0, 0, time.UTC)

	err := suite.storage.RegisterSessionStop(suite.chargerID, model.StopChargingSession{
		ID:     244,
		Start:  start244,
		Stop:   stop244,
		Energy: 55.227043,
	})
	suite.Require().NoError(err)

	err = suite.storage.RegisterSessionStart(suite.chargerID, model.StartChargingSession{ID: 245, Start: start245})
	suite.Require().NoError(err)

	err = suite.storage.RegisterSessionStart(suite.chargerID, model.StartChargingSession{ID: 244, Start: start244})
	suite.Require().NoError(err)

	got, err := suite.storage.LatestSessionsByChargerID(suite.chargerID)
	suite.Require().NoError(err)
	suite.Equal(&db.ChargingSession{ID: 245, Start: start245}, got.Latest())
	suite.Equal(&db.ChargingSession{
		ID:     244,
		Start:  start244,
		Stop:   stop244,
		Energy: 55.227043,
	}, got.Previous())
}

func (suite *SessionStorageSuite) TestGetSessionNonExistChargerID() {
	result, err := suite.storage.LatestSessionsByChargerID(suite.chargerID)

	require.NoError(suite.T(), err)
	assert.Empty(suite.T(), result)
}
