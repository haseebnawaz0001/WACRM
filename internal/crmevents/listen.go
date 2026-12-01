package crmevents

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"time"

	"github.com/jackc/pgx/v5/stdlib"
	"gorm.io/gorm"
)

// NotifyChannel is the Postgres channel PublishTx notifies and the relay
// listens on (COR-38). The notification carries no payload: it only says
// "the outbox has something new", and the relay reads the rows itself.
const NotifyChannel = "crm_event_outbox"

var errListenUnsupported = errors.New("crmevents: database driver cannot LISTEN")

// notify wakes listening relays when the surrounding transaction commits.
// Postgres delivers a notification only on commit, and folds identical ones
// in a transaction into one, so a mutation that publishes several events
// still costs a single wake-up.
func notify(tx *gorm.DB) error {
	if tx.Dialector == nil || tx.Dialector.Name() != "postgres" {
		return nil
	}
	return tx.Exec("SELECT pg_notify(?, '')", NotifyChannel).Error
}

// listen holds one connection in LISTEN and signals wake for every
// notification. While it is connected the relay polls only at
// FallbackInterval; when the connection drops it falls back to Interval
// until it reconnects.
func (r *Relay) listen(ctx context.Context, wake chan<- struct{}) {
	sqlDB, err := r.DB.DB()
	if err != nil {
		r.Log.Warn("CRM event relay cannot LISTEN; polling instead", "error", err)
		return
	}

	backoff := time.Second
	for ctx.Err() == nil {
		err := r.listenOnce(ctx, sqlDB, wake)
		r.listening.Store(false)
		if ctx.Err() != nil {
			return
		}
		if errors.Is(err, errListenUnsupported) {
			r.Log.Info("CRM event relay is polling: the database driver does not support LISTEN")
			return
		}
		r.Log.Warn("CRM event relay lost its LISTEN connection; polling until it reconnects", "error", err)

		select {
		case <-ctx.Done():
			return
		case <-time.After(backoff):
		}
		backoff = min(backoff*2, 30*time.Second)
	}
}

func (r *Relay) listenOnce(ctx context.Context, sqlDB *sql.DB, wake chan<- struct{}) error {
	conn, err := sqlDB.Conn(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = conn.Close() }()

	return conn.Raw(func(driverConn any) error {
		sc, ok := driverConn.(*stdlib.Conn)
		if !ok {
			return errListenUnsupported
		}
		pc := sc.Conn()
		if _, err := pc.Exec(ctx, "LISTEN "+NotifyChannel); err != nil {
			// ErrBadConn makes database/sql discard the connection
			// rather than return it to the pool half set up.
			return errors.Join(err, driver.ErrBadConn)
		}
		r.listening.Store(true)
		// Anything published while nobody was listening has to be found
		// by a pass, not a notification.
		signal(wake)

		for {
			if _, err := pc.WaitForNotification(ctx); err != nil {
				// Never hand a LISTENing connection back to the pool.
				return errors.Join(err, driver.ErrBadConn)
			}
			signal(wake)
		}
	})
}

func signal(ch chan<- struct{}) {
	select {
	case ch <- struct{}{}:
	default:
	}
}
