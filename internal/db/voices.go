package db

import (
	"context"
	"database/sql"
	"errors"
	"strings"

	v1 "github.com/lotekrelay/nebu/pkg/proto/nebu/v1"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
)

// A voice as stored: the record, who owns it, and the digest its clip is kept under
type VoiceRow struct {
	Voice  *v1.Voice
	Owner  ChatOwner
	Digest string
}

const voiceColumns = `id, provider, subject, name, kind, shared, body, digest, created_at, updated_at`

// Whether an insert or update failed because the owner already has a voice of the name
func IsDuplicate(err error) bool {
	return err != nil && strings.Contains(err.Error(), "UNIQUE constraint failed")
}

// The fields of a voice kept in its body, the ones with columns of their own left out
func voiceBody(v *v1.Voice) (string, error) {
	kept := proto.Clone(v).(*v1.Voice)
	kept.Id, kept.Name, kept.Kind, kept.Shared, kept.CreatedAt, kept.UpdatedAt, kept.Mine, kept.Error = "", "", 0, false, nil, nil, false, ""
	body, err := protojson.MarshalOptions{UseProtoNames: true}.Marshal(kept)
	return string(body), err
}

func scanVoice(rows *sql.Rows) (*VoiceRow, error) {
	row := &VoiceRow{Voice: &v1.Voice{}}
	v := row.Voice
	var body string
	var kind int32
	if err := rows.Scan(&v.Id, &row.Owner.Provider, &row.Owner.Subject, &v.Name, &kind, &v.Shared, &body, &row.Digest, at{&v.CreatedAt}, at{&v.UpdatedAt}); err != nil {
		return nil, err
	}
	saved := &v1.Voice{}
	if err := (protojson.UnmarshalOptions{DiscardUnknown: true}).Unmarshal([]byte(body), saved); err != nil {
		return nil, err
	}
	saved.Id, saved.Name, saved.Kind, saved.Shared, saved.CreatedAt, saved.UpdatedAt = v.Id, v.Name, v1.VoiceKind(kind), v.Shared, v.CreatedAt, v.UpdatedAt
	row.Voice = saved
	return row, nil
}

// Inserts a voice of the owner's, failing with a duplicate when the owner has one of the name
func (d *DB) InsertVoice(ctx context.Context, owner ChatOwner, v *v1.Voice, digest string) error {
	body, err := voiceBody(v)
	if err != nil {
		return err
	}
	_, err = d.sql.ExecContext(ctx, `INSERT INTO voices (`+voiceColumns+`) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		v.GetId(), owner.Provider, owner.Subject, v.GetName(), int32(v.GetKind()), v.GetShared(), body, digest, stamp(v.GetCreatedAt().AsTime()), stamp(v.GetUpdatedAt().AsTime()))
	return err
}

// Replaces a voice of the owner's, reporting whether the owner has it, and answers the digest its clip was kept under
// before when no other voice still uses it
func (d *DB) UpdateVoice(ctx context.Context, owner ChatOwner, v *v1.Voice, digest string) (bool, string, error) {
	body, err := voiceBody(v)
	if err != nil {
		return false, "", err
	}
	tx, err := d.sql.BeginTx(ctx, nil)
	if err != nil {
		return false, "", err
	}
	defer tx.Rollback()
	var before string
	err = tx.QueryRowContext(ctx, `SELECT digest FROM voices WHERE id = ? AND provider = ? AND subject = ?`, v.GetId(), owner.Provider, owner.Subject).Scan(&before)
	if errors.Is(err, sql.ErrNoRows) {
		return false, "", nil
	}
	if err != nil {
		return false, "", err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE voices SET name = ?, kind = ?, shared = ?, body = ?, digest = ?, updated_at = ? WHERE id = ?`,
		v.GetName(), int32(v.GetKind()), v.GetShared(), body, digest, stamp(v.GetUpdatedAt().AsTime()), v.GetId()); err != nil {
		return false, "", err
	}
	orphan, err := orphanedVoiceDigest(ctx, tx, before, digest)
	if err != nil {
		return false, "", err
	}
	return true, orphan, tx.Commit()
}

// The digest before a change when it is no longer the voice's and no row refers to it, empty otherwise
func orphanedVoiceDigest(ctx context.Context, tx *sql.Tx, before, now string) (string, error) {
	if before == "" || before == now {
		return "", nil
	}
	var left int
	if err := tx.QueryRowContext(ctx, `SELECT (SELECT COUNT(*) FROM voices WHERE digest = ?) + (SELECT COUNT(*) FROM chat_files WHERE digest = ?)`, before, before).Scan(&left); err != nil {
		return "", err
	}
	if left > 0 {
		return "", nil
	}
	return before, nil
}

// Removes a voice of the owner's, reporting whether the owner had it, and answers its clip's digest when no row still uses it
func (d *DB) DeleteVoice(ctx context.Context, owner ChatOwner, id string) (bool, string, error) {
	tx, err := d.sql.BeginTx(ctx, nil)
	if err != nil {
		return false, "", err
	}
	defer tx.Rollback()
	var before string
	err = tx.QueryRowContext(ctx, `SELECT digest FROM voices WHERE id = ? AND provider = ? AND subject = ?`, id, owner.Provider, owner.Subject).Scan(&before)
	if errors.Is(err, sql.ErrNoRows) {
		return false, "", nil
	}
	if err != nil {
		return false, "", err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM voices WHERE id = ?`, id); err != nil {
		return false, "", err
	}
	orphan, err := orphanedVoiceDigest(ctx, tx, before, "")
	if err != nil {
		return false, "", err
	}
	return true, orphan, tx.Commit()
}

// The owner's voices and every shared one, the owner's first, each by name
func (d *DB) ListVoices(ctx context.Context, owner ChatOwner) ([]*VoiceRow, error) {
	return list(ctx, d, `SELECT `+voiceColumns+` FROM voices WHERE (provider = ? AND subject = ?) OR shared = 1
		ORDER BY (provider = ? AND subject = ?) DESC, name, created_at, id`, scanVoice, owner.Provider, owner.Subject, owner.Provider, owner.Subject)
}

// The voice an owner means by an id or a name: their own of that id or name, else a shared one, the oldest when
// several accounts share the name
func (d *DB) FindVoice(ctx context.Context, owner ChatOwner, ref string) (*VoiceRow, error) {
	rows, err := list(ctx, d, `SELECT `+voiceColumns+` FROM voices
		WHERE (id = ? OR name = ?) AND ((provider = ? AND subject = ?) OR shared = 1)
		ORDER BY (provider = ? AND subject = ?) DESC, (id = ?) DESC, created_at, id LIMIT 1`, scanVoice, ref, ref, owner.Provider, owner.Subject, owner.Provider, owner.Subject, ref)
	return one(rows, err, "voice", ref)
}

// The digests every voice's clip lives under, what the content store keeps through a sweep
func (d *DB) VoiceDigests(ctx context.Context) ([]string, error) {
	return d.strings(ctx, `SELECT DISTINCT digest FROM voices WHERE digest != '' ORDER BY digest`)
}
