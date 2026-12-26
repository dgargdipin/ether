package config

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strconv"
)

// UpdateInTransaction saves a settings change alongside a database mutation.
// Shared settings participate directly in the database transaction. The
// local file is written before commit and restored if commit fails.
func (s *Store) UpdateInTransaction(ctx context.Context, db *sql.DB, edit func(*Config) error, mutate func(*sql.Tx) error) (committed bool, err error) {
	err = s.policyUpdate(func() error {
		writeErr := s.updateInTransaction(ctx, db, edit, mutate)
		committed = writeErr == nil
		return writeErr
	})
	return committed, err
}

func (s *Store) updateInTransaction(ctx context.Context, db *sql.DB, edit func(*Config) error, mutate func(*sql.Tx) error) error {
	s.writeMu.Lock()
	publish, err := s.commitUpdate(ctx, db, edit, mutate)
	s.writeMu.Unlock()
	if err != nil {
		return err
	}
	if publish != nil {
		publish()
	}
	return nil
}

func (s *Store) commitUpdate(ctx context.Context, db *sql.DB, edit func(*Config) error, mutate func(*sql.Tx) error) (func(), error) {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if err := mutate(tx); err != nil {
		return nil, err
	}
	before := s.storedConfig()
	next, err := s.prepareUpdate(before, edit)
	if err != nil {
		return nil, err
	}
	s.mu.RLock()
	backend, version, notifier, opts := s.shared, s.sharedVer, s.notifier, s.sharedOpts
	s.mu.RUnlock()
	changed := !sameConfig(before, next)
	sharedChanged := false
	if changed {
		if err := s.backupSettings(); err != nil {
			return nil, err
		}
	}
	if backend != nil {
		saver, ok := backend.(interface {
			LoadSharedTx(context.Context, *sql.Tx) (SharedDoc, bool, error)
			SaveSharedTx(context.Context, *sql.Tx, SharedDoc, int64) (int64, error)
			LockSharedVersion(context.Context, *sql.Tx) (int64, error)
		})
		if !ok {
			return nil, errors.New("Could not save viewer rules with the viewer change.")
		}
		sharedBefore, sharedNext := SharedJSON(before), SharedJSON(next)
		sharedChanged = !bytes.Equal(sharedBefore, sharedNext)
		if !sharedChanged {
			current, err := saver.LockSharedVersion(ctx, tx)
			if err != nil {
				return nil, err
			}
			if current != version {
				return nil, ErrSharedConflict
			}
		} else {
			stored, found, err := saver.LoadSharedTx(ctx, tx)
			if err != nil {
				return nil, err
			}
			if !found || stored.Version != version {
				return nil, ErrSharedConflict
			}
			plain, err := s.openShared(stored)
			if err != nil {
				return nil, err
			}
			plain, err = patchShared(plain, sharedBefore, sharedNext)
			if err != nil {
				return nil, err
			}
			doc, err := s.sealShared(plain)
			if err != nil {
				return nil, err
			}
			version, err = saver.SaveSharedTx(ctx, tx, SharedDoc{Doc: doc, KeyFingerprint: s.KeyFingerprint()}, version)
			if err != nil {
				return nil, fmt.Errorf("could not save shared viewer rules: %w", err)
			}
		}
	}
	if !changed {
		return nil, tx.Commit()
	}
	if err := s.saveCfg(next); err != nil {
		return nil, fmt.Errorf("could not save viewer rules: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return nil, errors.Join(err, s.saveCfg(before))
	}
	s.mu.Lock()
	s.setConfigs(next)
	effective := s.Read()
	s.sharedVer = version
	s.generation++
	subs := append([]func(Config){}, s.subs...)
	s.mu.Unlock()
	return func() {
		if sharedChanged && notifier != nil {
			notifyCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), opts.Timeout)
			defer cancel()
			if err := notifier.Publish(notifyCtx, SharedTopic, []byte(strconv.FormatInt(version, 10))); err != nil {
				opts.Logger.Warn("config: announce shared settings change", "err", err)
			}
		}
		for _, f := range subs {
			f(clone(effective))
		}
	}, nil
}
