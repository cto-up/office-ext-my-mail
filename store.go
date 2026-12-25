package main

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	officeext "github.com/cto-up/office-ext-go"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

// migrations make the service's own tables. None holds a word of an email, a
// name or an address: draft is a random id written in the draft itself, which
// stays in the person's mailbox; owner and approved are keyed hashes.
var migrations = []string{
	`CREATE TABLE {prefix}_mailboxes (
		installation_id uuid NOT NULL REFERENCES {prefix}_installations (id) ON DELETE CASCADE,
		connection_id uuid NOT NULL,
		imap text NOT NULL,
		smtp text NOT NULL,
		owner text NOT NULL DEFAULT '',
		PRIMARY KEY (installation_id, connection_id)
	);
	CREATE TABLE {prefix}_sends (
		installation_id uuid NOT NULL,
		connection_id uuid NOT NULL,
		draft text NOT NULL,
		approved text NOT NULL,
		state text NOT NULL,
		reason text NOT NULL DEFAULT '',
		recipient integer NOT NULL DEFAULT 0,
		attempts integer NOT NULL DEFAULT 0,
		asked_at timestamptz NOT NULL,
		ended_at timestamptz,
		filed boolean NOT NULL DEFAULT false,
		next_at timestamptz NOT NULL,
		lease text NOT NULL DEFAULT '',
		lease_until timestamptz NOT NULL DEFAULT '-infinity',
		PRIMARY KEY (installation_id, connection_id, draft),
		FOREIGN KEY (installation_id, connection_id) REFERENCES {prefix}_mailboxes ON DELETE CASCADE
	);
	CREATE INDEX {prefix}_sends_next ON {prefix}_sends (next_at);
	CREATE TABLE {prefix}_sent_days (
		installation_id uuid NOT NULL,
		connection_id uuid NOT NULL,
		day date NOT NULL,
		n integer NOT NULL,
		PRIMARY KEY (installation_id, connection_id, day),
		FOREIGN KEY (installation_id, connection_id) REFERENCES {prefix}_mailboxes ON DELETE CASCADE
	);`,
}

type store struct{ pool *pgxpool.Pool }

func openStore(s officeext.Store) (*store, error) {
	pg, ok := s.(*officeext.PostgresStore)
	if !ok {
		return nil, errors.New("this service needs a database: set DATABASE_URL")
	}
	return &store{pg.Pool()}, nil
}

// sql writes the tables' prefix, as in the migrations.
func sql(q string) string { return strings.ReplaceAll(q, "{prefix}", "ctoup_mymail") }

func (s *store) exec(ctx context.Context, what, q string, args ...any) (int64, error) {
	tag, err := s.pool.Exec(ctx, sql(q), args...)
	if err != nil {
		return 0, fmt.Errorf("%s: %w", what, err)
	}
	return tag.RowsAffected(), nil
}

// sealed is a hash nobody can guess the text of from the database alone: its
// key is the person's own settings, which are encrypted.
func sealed(settings json.RawMessage, text []byte) string {
	h := hmac.New(sha256.New, settings)
	_, _ = h.Write(text)
	return hex.EncodeToString(h.Sum(nil))
}

func (s *store) connect(ctx context.Context, k key, at servers) error {
	_, err := s.exec(ctx, "save the mailbox", `INSERT INTO {prefix}_mailboxes (installation_id, connection_id, imap, smtp) VALUES ($1, $2, $3, $4)
		ON CONFLICT (installation_id, connection_id) DO UPDATE SET imap = EXCLUDED.imap, smtp = EXCLUDED.smtp, owner = ''`, k.installation, k.connection, at.IMAP, at.SMTP)
	return err
}

func (s *store) disconnect(ctx context.Context, k key) error {
	_, err := s.exec(ctx, "forget the mailbox", `DELETE FROM {prefix}_mailboxes WHERE installation_id = $1 AND connection_id = $2`, k.installation, k.connection)
	return err
}

func (s *store) servers(ctx context.Context, k key) (at servers, err error) {
	err = s.pool.QueryRow(ctx, sql(`SELECT imap, smtp FROM {prefix}_mailboxes WHERE installation_id = $1 AND connection_id = $2`), k.installation, k.connection).Scan(&at.IMAP, &at.SMTP)
	if err != nil {
		return at, fmt.Errorf("find the mailbox: %w", err)
	}
	return at, nil
}

// owned says whether a mailbox is owner's. The first person who asks with it is:
// Office tells whose connection it is with their first request only.
func (s *store) owned(ctx context.Context, k key, owner string) (bool, error) {
	n, err := s.exec(ctx, "check whose mailbox it is", `UPDATE {prefix}_mailboxes SET owner = $3 WHERE installation_id = $1 AND connection_id = $2 AND owner IN ('', $3)`,
		k.installation, k.connection, owner)
	return n == 1, err
}

// The states of a sending. A stop in opening left nothing with the mail server;
// a stop in handing may have.
const (
	stateWaiting = "waiting"
	stateOpening = "opening"
	stateHanding = "handing"
	stateSent    = "sent"
	stateFailed  = "failed"
	stateUnsure  = "unsure"
)

const (
	undoTime  = 10 * time.Second
	leaseTime = time.Minute
	// doneKept is how long a page can still hear that an email was sent.
	doneKept = time.Hour
	// giveUpAfter is how long an email waits for a server that does not take it.
	giveUpAfter = 15 * time.Minute
	// fileUntil is how long the copy in Sent is tried.
	fileUntil = 7 * 24 * time.Hour
)

// sending is an email a person asked to send.
type sending struct {
	key
	Draft, Approved, State, Reason, Lease string
	Recipient, Attempts                   int
	Asked                                 time.Time
	Ended                                 *time.Time
	Filed                                 bool
}

const sendingColumns = `installation_id::text, connection_id::text, draft, approved, state, reason, lease, recipient, attempts, asked_at, ended_at, filed`

func scanSending(row pgx.CollectableRow) (r sending, err error) {
	err = row.Scan(&r.installation, &r.connection, &r.Draft, &r.Approved, &r.State, &r.Reason, &r.Lease, &r.Recipient, &r.Attempts, &r.Asked, &r.Ended, &r.Filed)
	return r, err
}

func (s *store) sendings(ctx context.Context, k key) ([]sending, error) {
	rows, err := s.pool.Query(ctx, sql(`SELECT `+sendingColumns+` FROM {prefix}_sends WHERE installation_id = $1 AND connection_id = $2 ORDER BY asked_at DESC, draft`), k.installation, k.connection)
	if err != nil {
		return nil, fmt.Errorf("read the sendings: %w", err)
	}
	return pgx.CollectRows(rows, scanSending)
}

func (s *store) sending(ctx context.Context, k key, draft string) (sending, bool, error) {
	all, err := s.sendings(ctx, k)
	for _, r := range all {
		if r.Draft == draft {
			return r, true, err
		}
	}
	return sending{}, false, err
}

// ask notes that a person asked to send a draft, which leaves after undoTime.
// false when it is leaving or has left already, or may have and again is false.
func (s *store) ask(ctx context.Context, k key, draft, approved string, again bool, undo time.Duration) (bool, error) {
	n, err := s.exec(ctx, "note the sending", `INSERT INTO {prefix}_sends AS s (installation_id, connection_id, draft, approved, state, asked_at, next_at)
		VALUES ($1, $2, $3, $4, 'waiting', now(), now() + make_interval(secs => $6::float8))
		ON CONFLICT (installation_id, connection_id, draft) DO UPDATE SET approved = EXCLUDED.approved, state = 'waiting', reason = '', recipient = 0, attempts = 0,
			asked_at = now(), ended_at = NULL, next_at = EXCLUDED.next_at, lease = '', filed = false
		WHERE s.state = 'failed' OR (s.state = 'unsure' AND $5)`, k.installation, k.connection, draft, approved, again, undo.Seconds())
	return n == 1, err
}

// takeBack is Undo, until the email is given to the server.
func (s *store) takeBack(ctx context.Context, k key, draft string) (bool, error) {
	n, err := s.exec(ctx, "take back the sending", `DELETE FROM {prefix}_sends WHERE installation_id = $1 AND connection_id = $2 AND draft = $3 AND state IN ('waiting', 'opening', 'failed')`,
		k.installation, k.connection, draft)
	return n == 1, err
}

// itWasSent is the person's word, on an email that may have been.
func (s *store) itWasSent(ctx context.Context, k key, draft string) (bool, error) {
	n, err := s.exec(ctx, "note that it was sent", `UPDATE {prefix}_sends SET state = 'sent', reason = '', filed = false, attempts = 0, lease = '', next_at = now()
		WHERE installation_id = $1 AND connection_id = $2 AND draft = $3 AND state = 'unsure'`, k.installation, k.connection, draft)
	return n == 1, err
}

func (s *store) dropFailed(ctx context.Context, k key, draft string) error {
	_, err := s.exec(ctx, "forget a sending", `DELETE FROM {prefix}_sends WHERE installation_id = $1 AND connection_id = $2 AND draft = $3 AND state = 'failed'`, k.installation, k.connection, draft)
	return err
}

// sweep gives back what a stopped service had in hand, and forgets what is over.
// It returns whose emails now may have been sent.
func (s *store) sweep(ctx context.Context) ([]key, error) {
	if _, err := s.exec(ctx, "take up the sendings again", `UPDATE {prefix}_sends SET state = CASE WHEN state = 'opening' THEN 'waiting' ELSE state END, lease = ''
		WHERE lease <> '' AND state IN ('opening', 'sent') AND lease_until < now()`); err != nil {
		return nil, err
	}
	// The lease stays: whoever still has it may yet say what became of it.
	rows, err := s.pool.Query(ctx, sql(`UPDATE {prefix}_sends SET state = 'unsure', ended_at = now() WHERE state = 'handing' AND lease_until < now()
		RETURNING installation_id::text, connection_id::text`))
	if err != nil {
		return nil, fmt.Errorf("find what may have been sent: %w", err)
	}
	unsure, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (k key, err error) {
		err = row.Scan(&k.installation, &k.connection)
		return k, err
	})
	if err != nil {
		return nil, fmt.Errorf("find what may have been sent: %w", err)
	}
	if _, err := s.exec(ctx, "forget what was sent", `DELETE FROM {prefix}_sends WHERE state = 'sent' AND ended_at < now() - make_interval(secs => CASE WHEN filed THEN $1::float8 ELSE $2::float8 END)`,
		doneKept.Seconds(), fileUntil.Seconds()); err != nil {
		return nil, err
	}
	_, err = s.exec(ctx, "forget the counts of yesterday", `DELETE FROM {prefix}_sent_days WHERE day < (now() AT TIME ZONE 'UTC')::date`)
	return unsure, err
}

// claim takes one email that is due, to send it or to file its copy.
func (s *store) claim(ctx context.Context) (sending, bool, error) {
	rows, err := s.pool.Query(ctx, sql(`UPDATE {prefix}_sends SET state = CASE WHEN state = 'waiting' THEN 'opening' ELSE state END, attempts = attempts + 1,
			lease = $1, lease_until = now() + make_interval(secs => $2::float8)
		WHERE (installation_id, connection_id, draft) = (SELECT installation_id, connection_id, draft FROM {prefix}_sends
			WHERE next_at <= now() AND lease = '' AND (state = 'waiting' OR (state = 'sent' AND NOT filed)) ORDER BY next_at LIMIT 1 FOR UPDATE SKIP LOCKED)
		RETURNING `+sendingColumns), rand.Text(), leaseTime.Seconds())
	if err != nil {
		return sending{}, false, fmt.Errorf("take a sending: %w", err)
	}
	r, err := pgx.CollectExactlyOneRow(rows, scanSending)
	if errors.Is(err, pgx.ErrNoRows) {
		return r, false, nil
	}
	if err != nil {
		return r, false, fmt.Errorf("take a sending: %w", err)
	}
	return r, true, nil
}

// nextDue is how long until something is due, at most the most given.
func (s *store) nextDue(ctx context.Context, most time.Duration) (time.Duration, error) {
	var secs float64
	err := s.pool.QueryRow(ctx, sql(`SELECT COALESCE(extract(epoch FROM min(CASE WHEN lease <> '' THEN lease_until ELSE next_at END) - now()), $1)::float8 FROM {prefix}_sends
		WHERE state IN ('waiting', 'opening', 'handing') OR (state = 'sent' AND NOT filed)`), most.Seconds()).Scan(&secs)
	if err != nil {
		return most, fmt.Errorf("find what is due: %w", err)
	}
	return min(max(time.Duration(secs*float64(time.Second)), 0), most), nil
}

func (s *store) renew(ctx context.Context, r sending) error {
	_, err := s.exec(ctx, "keep a sending", `UPDATE {prefix}_sends SET lease_until = now() + make_interval(secs => $2::float8) WHERE lease = $1`, r.Lease, leaseTime.Seconds())
	return err
}

// errTakenBack: the person undid it, or another instance has it.
var errTakenBack = errors.New("the sending was taken back")

var errDayFull = errors.New("the emails of the day are sent")

// handOver is the last moment an email can be taken back. It counts it.
func (s *store) handOver(ctx context.Context, r sending) error {
	return pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, sql(`UPDATE {prefix}_sends SET state = 'handing', lease_until = now() + make_interval(secs => $2::float8)
			WHERE lease = $1 AND state = 'opening' AND lease_until > now()`), r.Lease, leaseTime.Seconds())
		if err != nil {
			return fmt.Errorf("hand over an email: %w", err)
		}
		if tag.RowsAffected() == 0 {
			return errTakenBack
		}
		return count(ctx, tx, r.key)
	})
}

type execer interface {
	Exec(ctx context.Context, q string, args ...any) (pgconn.CommandTag, error)
}

// count is one more email of the day, or errDayFull.
func count(ctx context.Context, db execer, k key) error {
	tag, err := db.Exec(ctx, sql(`INSERT INTO {prefix}_sent_days AS d (installation_id, connection_id, day, n) VALUES ($1, $2, (now() AT TIME ZONE 'UTC')::date, 1)
		ON CONFLICT (installation_id, connection_id, day) DO UPDATE SET n = d.n + 1 WHERE d.n < $3`), k.installation, k.connection, maxSentADay)
	if err != nil {
		return fmt.Errorf("count an email: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return errDayFull
	}
	return nil
}

// uncount is for an email the server surely refused.
func (s *store) uncount(ctx context.Context, k key) error {
	_, err := s.exec(ctx, "uncount an email", `UPDATE {prefix}_sent_days SET n = n - 1 WHERE installation_id = $1 AND connection_id = $2 AND day = (now() AT TIME ZONE 'UTC')::date AND n > 0`,
		k.installation, k.connection)
	return err
}

func (s *store) sentToday(ctx context.Context, k key) (n int, err error) {
	err = s.pool.QueryRow(ctx, sql(`SELECT COALESCE(sum(n), 0)::int FROM {prefix}_sent_days WHERE installation_id = $1 AND connection_id = $2 AND day = (now() AT TIME ZONE 'UTC')::date`),
		k.installation, k.connection).Scan(&n)
	if err != nil {
		return 0, fmt.Errorf("count the emails of the day: %w", err)
	}
	return n, nil
}

// ended notes what became of one try. false when the row is gone: the person
// took it back or disconnected.
func (s *store) ended(ctx context.Context, r sending, o outcome, wait time.Duration) (bool, error) {
	n, err := s.exec(ctx, "note a sending", `UPDATE {prefix}_sends SET state = $2, reason = $3, recipient = $4, lease = '', attempts = CASE WHEN $2 = 'sent' THEN 0 ELSE attempts END,
			ended_at = CASE WHEN $2 = 'waiting' THEN NULL ELSE now() END, next_at = now() + make_interval(secs => $5::float8)
		WHERE lease = $1 AND state IN ('opening', 'handing', 'unsure')`, r.Lease, o.state, o.reason, o.recipient, wait.Seconds())
	return n == 1, err
}

func (s *store) filed(ctx context.Context, r sending, done bool, wait time.Duration) error {
	_, err := s.exec(ctx, "note the copy of an email", `UPDATE {prefix}_sends SET filed = $2, lease = '', next_at = now() + make_interval(secs => $3::float8) WHERE lease = $1`, r.Lease, done, wait.Seconds())
	return err
}
