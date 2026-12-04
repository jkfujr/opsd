package sharedsql

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

const RequestCredentialTTL = 24 * time.Hour

// 真实来源由成员公钥导出，只含十六进制字符。空来源仍留给旧版回执。
const registrationOrigin = "@opsd-2b-registration"
const intentOrigin = "@opsd-2b-intent"
const repeatOrigin = "@opsd-2b-repeat"

var ErrRequestCredentialExpired = errors.New("原请求凭证已过期")
var ErrRequestAlreadyDispatched = errors.New("原请求已经发往目标")

func (s *Store) RequestRegistration(ctx context.Context, actor, key string) (Receipt, error) {
	return s.Receipt(ctx, Receipt{Origin: registrationOrigin, Actor: actor, Key: key})
}

func (s *Store) RegisterRequest(ctx context.Context, node string, entry Receipt, repeat string) (Receipt, error) {
	entry.Origin = registrationOrigin
	err := s.Transact(ctx, node, false, func(tx *Tx) error {
		prior, err := tx.Receipt(ctx, entry)
		if err == nil {
			entry = prior
			return nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if repeat != "" {
			// 限制同一意图同时只有一枚待消费的确认。
			prior, err = tx.Receipt(ctx, Receipt{Origin: repeatOrigin, Actor: entry.Actor, Key: repeat})
			if err == nil && time.Since(prior.CreatedAt) < time.Minute {
				return ErrConflict
			}
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return err
			}
			if _, err := tx.ExecContext(ctx, "DELETE FROM shared_requests WHERE origin=? AND actor=? AND request_key=?", repeatOrigin, entry.Actor, repeat); err != nil {
				return err
			}
			if err := tx.SaveReceipt(ctx, Receipt{Origin: repeatOrigin, Actor: entry.Actor, Key: repeat, Kind: "repeat", ResourceID: entry.Key, Result: []byte("{}"), CreatedAt: entry.CreatedAt}); err != nil {
				return err
			}
		}
		return tx.SaveReceipt(ctx, entry)
	})
	return entry, err
}

func (s *Store) RequestRegistrations(ctx context.Context, actor string) ([]Receipt, error) {
	ctx, finish := s.ObserveRead(ctx)
	rows, err := s.DB.QueryContext(ctx, "SELECT request_key,digest,kind,resource_id,result,created_at FROM shared_requests WHERE origin=? AND actor=? AND kind<>'checked' ORDER BY created_at DESC", registrationOrigin, actor)
	if err != nil {
		finish(err)
		return nil, err
	}
	defer rows.Close()
	var items []Receipt
	for rows.Next() {
		item := Receipt{Origin: registrationOrigin, Actor: actor}
		if err = rows.Scan(&item.Key, &item.Digest, &item.Kind, &item.ResourceID, &item.Result, &item.CreatedAt); err != nil {
			finish(err)
			return nil, err
		}
		items = append(items, item)
	}
	err = rows.Err()
	finish(err)
	return items, err
}

func (s *Store) MarkRegistrationChecked(ctx context.Context, node, actor, key string) error {
	return s.Transact(ctx, node, false, func(tx *Tx) error {
		_, err := tx.ExecContext(ctx, "UPDATE shared_requests SET kind='checked' WHERE origin=? AND actor=? AND request_key=?", registrationOrigin, actor, key)
		return err
	})
}

func (s *Store) RequestIntent(ctx context.Context, actor, digest string) (Receipt, error) {
	return s.Receipt(ctx, Receipt{Origin: intentOrigin, Actor: actor, Key: digest})
}

// ClaimRequestIntent 在受理事务中比较原操作，认领成功才替换去重行。
func (t *Tx) ClaimRequestIntent(ctx context.Context, actor, digest, key, operation, replaces string, repeat bool) error {
	entry := Receipt{Origin: intentOrigin, Actor: actor, Key: digest, Kind: "intent", ResourceID: operation, Result: []byte(key)}
	prior, err := t.Receipt(ctx, entry)
	if err == nil {
		if prior.ResourceID == operation && string(prior.Result) == key {
			return ErrRequestAlreadyDispatched
		}
		if prior.ResourceID != replaces {
			return ErrConflict
		}
	} else if !errors.Is(err, sql.ErrNoRows) {
		return err
	} else if replaces != "" {
		return ErrConflict
	}
	if repeat {
		confirmed, err := t.Receipt(ctx, Receipt{Origin: repeatOrigin, Actor: actor, Key: digest})
		if err != nil || confirmed.ResourceID != key || time.Since(confirmed.CreatedAt) >= time.Minute {
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return err
			}
			return ErrRequestCredentialExpired
		}
		if _, err := t.ExecContext(ctx, "DELETE FROM shared_requests WHERE origin=? AND actor=? AND request_key=?", repeatOrigin, actor, digest); err != nil {
			return err
		}
	}
	if replaces == "" {
		return t.SaveReceipt(ctx, entry)
	}
	_, err = t.ExecContext(ctx, "UPDATE shared_requests SET resource_id=?,result=?,created_at=CURRENT_TIMESTAMP(6) WHERE origin=? AND actor=? AND request_key=?", entry.ResourceID, entry.Result, intentOrigin, actor, digest)
	return err
}

func (t *Tx) RequestIntent(ctx context.Context, actor, digest string) (Receipt, error) {
	return t.Receipt(ctx, Receipt{Origin: intentOrigin, Actor: actor, Key: digest})
}

func (t *Tx) ReleaseIntent(ctx context.Context, actor, digest, operation, previous, previousKey string) error {
	if previous != "" && previousKey != "" {
		_, err := t.ExecContext(ctx, "UPDATE shared_requests SET resource_id=?,result=? WHERE origin=? AND actor=? AND request_key=? AND resource_id=?", previous, []byte(previousKey), intentOrigin, actor, digest, operation)
		return err
	}
	_, err := t.ExecContext(ctx, "DELETE FROM shared_requests WHERE origin=? AND actor=? AND request_key=? AND resource_id=?", intentOrigin, actor, digest, operation)
	return err
}
