package db

import (
	"bytes"
	"compress/gzip"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"time"

	v1 "github.com/lotekrelay/nebu/pkg/proto/nebu/v1"
	"google.golang.org/protobuf/proto"
)

const (
	// RFC3339 with all nine fraction digits so text order of start times matches time order.
	traceStamp = "2006-01-02T15:04:05.000000000Z07:00"
	// Rows deleted or updated per transaction during trace pruning so WAL stays bounded.
	tracePruneBatch = 500
	// Minimum payload length before transparent gzip compression is attempted.
	compressThreshold = 512
	// Maximum decompressed size accepted for one stored trace field (16 MiB safety bound).
	maxDecompressBytes = 16 << 20
	// Record blob length above which body stripping also scrubs tool call arguments and results.
	largeRecordBytes = 4096
)

// Four-byte magic prefix marking transparently gzip-compressed trace fields and records.
// Byte 0x00 cannot start valid JSON/UTF-8 trace text or a valid proto3 wire tag.
var ngzMagic = []byte{0x00, 'N', 'G', 'Z'}

var gzipWriterPool = sync.Pool{
	New: func() any {
		w, _ := gzip.NewWriterLevel(io.Discard, gzip.BestSpeed)
		return w
	},
}

// Which traces a listing returns.
type TraceQuery struct {
	// The subject whose traces are listed, ignored when AllOwners is set.
	Owner     string
	AllOwners bool
	// One route's traces when set.
	Route string
	// The kinds of trace listed, every kind when empty.
	Kinds []v1.TraceKind
	// Traces started at or after From and before To, either bound off when zero.
	From, To time.Time
	// Newest first, every match when zero.
	Limit int
	// Matches skipped before the first answered.
	Offset int
}

// PutTrace inserts or replaces a trace with transparently compressed bodies under the sending subject.
func (d *DB) PutTrace(ctx context.Context, owner string, t *v1.Trace) error {
	if t.GetId() == "" {
		return errors.New("trace has no id")
	}
	if err := t.GetStartedAt().CheckValid(); err != nil {
		return fmt.Errorf("trace %s start time: %w", t.GetId(), err)
	}
	bare := proto.Clone(t).(*v1.Trace)
	bare.Request, bare.UpstreamRequest, bare.Response, bare.Reasoning = "", "", "", ""
	record, err := proto.Marshal(bare)
	if err != nil {
		return err
	}
	_, err = d.sql.ExecContext(ctx, `INSERT OR REPLACE INTO traces (id, owner, route, kind, started_at, record, request, upstream_request, response, reasoning) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		t.GetId(), owner, t.GetRoute(), int32(t.GetKind()), traceTime(t.GetStartedAt().AsTime()),
		compressBytes(record),
		compressString(t.GetRequest()),
		compressString(t.GetUpstreamRequest()),
		compressString(t.GetResponse()),
		compressString(t.GetReasoning()),
	)
	return err
}

// ListTraces returns traces newest first by started_at without request, upstream_request, response, and reasoning bodies.
func (d *DB) ListTraces(ctx context.Context, q TraceQuery) ([]*v1.Trace, error) {
	if q.Limit < 0 {
		return nil, fmt.Errorf("trace limit %d is negative", q.Limit)
	}
	var where []string
	var args []any
	if !q.AllOwners {
		where, args = append(where, `owner = ?`), append(args, q.Owner)
	}
	if q.Route != "" {
		where, args = append(where, `route = ?`), append(args, q.Route)
	}
	if len(q.Kinds) > 0 {
		where = append(where, `kind IN (?`+strings.Repeat(`, ?`, len(q.Kinds)-1)+`)`)
		for _, k := range q.Kinds {
			args = append(args, int32(k))
		}
	}
	if !q.From.IsZero() {
		where, args = append(where, `started_at >= ?`), append(args, traceTime(q.From))
	}
	if !q.To.IsZero() {
		where, args = append(where, `started_at < ?`), append(args, traceTime(q.To))
	}
	query := `SELECT id, record FROM traces`
	if len(where) > 0 {
		query += ` WHERE ` + strings.Join(where, ` AND `)
	}
	query += ` ORDER BY started_at DESC, id DESC`
	switch {
	case q.Limit > 0:
		query, args = query+` LIMIT ? OFFSET ?`, append(args, q.Limit, q.Offset)
	case q.Offset > 0:
		query, args = query+` LIMIT -1 OFFSET ?`, append(args, q.Offset)
	}
	return list(ctx, d, query, func(rows *sql.Rows) (*v1.Trace, error) {
		var id string
		var record []byte
		if err := rows.Scan(&id, &record); err != nil {
			return nil, err
		}
		return unmarshalTrace(id, record)
	}, args...)
}

// GetTrace returns one trace with its bodies, or ErrNotFound when absent or owned by another subject.
func (d *DB) GetTrace(ctx context.Context, owner string, anyOwner bool, id string) (*v1.Trace, error) {
	query, args := `SELECT record, request, upstream_request, response, reasoning FROM traces WHERE id = ?`, []any{id}
	if !anyOwner {
		query, args = query+` AND owner = ?`, append(args, owner)
	}
	items, err := list(ctx, d, query, func(rows *sql.Rows) (*v1.Trace, error) {
		var record, reqRaw, upRaw, respRaw, reasonRaw []byte
		if err := rows.Scan(&record, &reqRaw, &upRaw, &respRaw, &reasonRaw); err != nil {
			return nil, err
		}
		t, err := unmarshalTrace(id, record)
		if err != nil {
			return nil, err
		}
		if t.Request, err = decompressString(reqRaw); err != nil {
			return nil, fmt.Errorf("trace %s request: %w", id, err)
		}
		if t.UpstreamRequest, err = decompressString(upRaw); err != nil {
			return nil, fmt.Errorf("trace %s upstream_request: %w", id, err)
		}
		if t.Response, err = decompressString(respRaw); err != nil {
			return nil, fmt.Errorf("trace %s response: %w", id, err)
		}
		if t.Reasoning, err = decompressString(reasonRaw); err != nil {
			return nil, fmt.Errorf("trace %s reasoning: %w", id, err)
		}
		return t, nil
	}, args...)
	return one(items, err, "trace", id)
}

// PruneTraces removes traces started before the cutoff in bounded batches, returning how many were removed.
func (d *DB) PruneTraces(ctx context.Context, before time.Time) (int64, error) {
	cutoff := traceTime(before)
	var total int64
	for {
		if err := ctx.Err(); err != nil {
			return total, err
		}
		res, err := d.sql.ExecContext(ctx,
			`DELETE FROM traces WHERE id IN (SELECT id FROM traces WHERE started_at < ? LIMIT ?)`,
			cutoff, tracePruneBatch)
		if err != nil {
			return total, err
		}
		n, err := res.RowsAffected()
		if err != nil {
			return total, err
		}
		total += n
		if n < tracePruneBatch {
			return total, nil
		}
	}
}

// PruneTraceBodies strips heavy request/response/reasoning bodies and large tool-call payloads
// from traces started before the cutoff while preserving lightweight trace metadata.
func (d *DB) PruneTraceBodies(ctx context.Context, before time.Time) (int64, error) {
	cutoff := traceTime(before)
	var total int64
	for {
		if err := ctx.Err(); err != nil {
			return total, err
		}
		n, err := d.stripTraceBodiesBatch(ctx, `started_at < ? AND (length(request) > 0 OR length(upstream_request) > 0 OR length(response) > 0 OR length(reasoning) > 0)`, []any{cutoff}, tracePruneBatch)
		if err != nil {
			return total, err
		}
		total += n
		if n < tracePruneBatch {
			return total, nil
		}
	}
}

// TraceStorageBytes reports the sum of stored payload bytes across all rows in the traces table.
func (d *DB) TraceStorageBytes(ctx context.Context) (uint64, error) {
	var total int64
	if err := d.reads.QueryRowContext(ctx, `SELECT COALESCE(SUM(length(record) + length(request) + length(upstream_request) + length(response) + length(reasoning)), 0) FROM traces`).Scan(&total); err != nil {
		return 0, err
	}
	return uint64(max(total, 0)), nil
}

// EnforceTraceBudget keeps stored trace payload bytes within maxBytes. When over budget, it targets
// 80% of maxBytes by first stripping bodies from oldest traces (preserving metadata), then deleting
// oldest traces only if metadata alone still exceeds the budget.
func (d *DB) EnforceTraceBudget(ctx context.Context, maxBytes uint64) (stripped int64, deleted int64, err error) {
	if maxBytes == 0 {
		return 0, 0, nil
	}
	total, err := d.TraceStorageBytes(ctx)
	if err != nil || total <= maxBytes {
		return 0, 0, err
	}
	target := maxBytes * 8 / 10
	// Phase 1: strip heavy bodies from oldest traces while retaining metadata.
	for total > target {
		if err := ctx.Err(); err != nil {
			return stripped, deleted, err
		}
		n, err := d.stripTraceBodiesBatch(ctx,
			`length(request) > 0 OR length(upstream_request) > 0 OR length(response) > 0 OR length(reasoning) > 0`,
			nil, tracePruneBatch)
		if err != nil {
			return stripped, deleted, err
		}
		if n == 0 {
			break
		}
		stripped += n
		if total, err = d.TraceStorageBytes(ctx); err != nil {
			return stripped, deleted, err
		}
	}
	// Phase 2: if metadata alone still exceeds target, delete oldest trace rows in batches.
	for total > target {
		if err := ctx.Err(); err != nil {
			return stripped, deleted, err
		}
		res, err := d.sql.ExecContext(ctx,
			`DELETE FROM traces WHERE id IN (SELECT id FROM traces ORDER BY started_at ASC, id ASC LIMIT ?)`,
			tracePruneBatch)
		if err != nil {
			return stripped, deleted, err
		}
		n, err := res.RowsAffected()
		if err != nil {
			return stripped, deleted, err
		}
		if n == 0 {
			break
		}
		deleted += n
		if total, err = d.TraceStorageBytes(ctx); err != nil {
			return stripped, deleted, err
		}
	}
	return stripped, deleted, nil
}

// CompressLegacyTraces gzip-compresses uncompressed trace payloads in place across one linear pass.
func (d *DB) CompressLegacyTraces(ctx context.Context, batchSize int) (int64, error) {
	if batchSize <= 0 {
		batchSize = 200
	}
	var updated int64
	lastID := ""
	for {
		if err := ctx.Err(); err != nil {
			return updated, err
		}
		type row struct {
			id                             string
			rec, req, up, resp, reasoning []byte
		}
		rows, err := d.reads.QueryContext(ctx,
			`SELECT id, record, request, upstream_request, response, reasoning FROM traces
			 WHERE id > ? AND (
				(typeof(request) = 'text' AND length(request) >= ?) OR
				(typeof(upstream_request) = 'text' AND length(upstream_request) >= ?) OR
				(typeof(response) = 'text' AND length(response) >= ?) OR
				(typeof(reasoning) = 'text' AND length(reasoning) >= ?) OR
				(length(record) >= ? AND substr(record, 1, 4) != ?)
			 ) ORDER BY id ASC LIMIT ?`,
			lastID, compressThreshold, compressThreshold, compressThreshold, compressThreshold, compressThreshold, ngzMagic, batchSize)
		if err != nil {
			return updated, err
		}
		var batch []row
		for rows.Next() {
			var r row
			if err := rows.Scan(&r.id, &r.rec, &r.req, &r.up, &r.resp, &r.reasoning); err != nil {
				rows.Close()
				return updated, err
			}
			batch = append(batch, r)
			lastID = r.id
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return updated, err
		}
		if len(batch) == 0 {
			return updated, nil
		}
		if err := d.tx(ctx, func(exec execFn) error {
			for _, r := range batch {
				nRec := compressRawIfUncompressed(r.rec, false)
				nReq := compressRawIfUncompressed(r.req, true)
				nUp := compressRawIfUncompressed(r.up, true)
				nResp := compressRawIfUncompressed(r.resp, true)
				nReason := compressRawIfUncompressed(r.reasoning, true)
				if !nRec.changed && !nReq.changed && !nUp.changed && !nResp.changed && !nReason.changed {
					continue
				}
				if err := exec(`UPDATE traces SET record = ?, request = ?, upstream_request = ?, response = ?, reasoning = ? WHERE id = ?`,
					nRec.val, nReq.val, nUp.val, nResp.val, nReason.val, r.id); err != nil {
					return err
				}
				updated++
			}
			return nil
		}); err != nil {
			return updated, err
		}
		if len(batch) < batchSize {
			return updated, nil
		}
	}
}

// DeleteTraces removes traces matching ids, restricted to owner unless anyOwner is set, and returns removed ids.
func (d *DB) DeleteTraces(ctx context.Context, owner string, anyOwner bool, ids []string) ([]string, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	tx, err := d.sql.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	var deleted []string
	seen := make(map[string]bool, len(ids))
	for _, id := range ids {
		if id == "" || seen[id] {
			continue
		}
		seen[id] = true
		var res sql.Result
		if anyOwner {
			res, err = tx.ExecContext(ctx, `DELETE FROM traces WHERE id = ?`, id)
		} else {
			res, err = tx.ExecContext(ctx, `DELETE FROM traces WHERE id = ? AND owner = ?`, id, owner)
		}
		if err != nil {
			return nil, err
		}
		n, err := res.RowsAffected()
		if err != nil {
			return nil, err
		}
		if n > 0 {
			deleted = append(deleted, id)
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return deleted, nil
}

// stripTraceBodiesBatch clears heavy body columns (and tool call payloads in oversized records)
// for up to limit oldest matching rows.
func (d *DB) stripTraceBodiesBatch(ctx context.Context, where string, args []any, limit int) (int64, error) {
	query := `SELECT id, record FROM traces WHERE ` + where + ` ORDER BY started_at ASC, id ASC LIMIT ?`
	qargs := append(append([]any{}, args...), limit)
	rows, err := d.reads.QueryContext(ctx, query, qargs...)
	if err != nil {
		return 0, err
	}
	type candidate struct {
		id     string
		record []byte
	}
	var batch []candidate
	for rows.Next() {
		var c candidate
		if err := rows.Scan(&c.id, &c.record); err != nil {
			rows.Close()
			return 0, err
		}
		batch = append(batch, c)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, err
	}
	if len(batch) == 0 {
		return 0, nil
	}
	var count int64
	err = d.tx(ctx, func(exec execFn) error {
		for _, c := range batch {
			if len(c.record) > largeRecordBytes {
				if slim, ok := stripRecordToolPayloads(c.id, c.record); ok {
					if err := exec(`UPDATE traces SET record = ?, request = '', upstream_request = '', response = '', reasoning = '' WHERE id = ?`, slim, c.id); err != nil {
						return err
					}
					count++
					continue
				}
			}
			if err := exec(`UPDATE traces SET request = '', upstream_request = '', response = '', reasoning = '' WHERE id = ?`, c.id); err != nil {
				return err
			}
			count++
		}
		return nil
	})
	return count, err
}

func stripRecordToolPayloads(id string, raw []byte) ([]byte, bool) {
	t, err := unmarshalTrace(id, raw)
	if err != nil || len(t.GetToolCalls()) == 0 {
		return nil, false
	}
	changed := false
	for _, tc := range t.GetToolCalls() {
		if tc.Arguments != "" || tc.Result != "" {
			tc.Arguments, tc.Result = "", ""
			changed = true
		}
	}
	if !changed {
		return nil, false
	}
	b, err := proto.Marshal(t)
	if err != nil {
		return nil, false
	}
	return compressBytes(b), true
}

type compressedVal struct {
	val     any
	changed bool
}

func compressRawIfUncompressed(raw []byte, asTextFallback bool) compressedVal {
	if len(raw) < compressThreshold || bytes.HasPrefix(raw, ngzMagic) {
		if asTextFallback {
			return compressedVal{val: string(raw)}
		}
		return compressedVal{val: raw}
	}
	if gz, ok := tryGzip(raw); ok {
		return compressedVal{val: gz, changed: true}
	}
	if asTextFallback {
		return compressedVal{val: string(raw)}
	}
	return compressedVal{val: raw}
}

func compressString(s string) any {
	if len(s) < compressThreshold {
		return s
	}
	if gz, ok := tryGzip([]byte(s)); ok {
		return gz
	}
	return s
}

func compressBytes(b []byte) []byte {
	if len(b) < compressThreshold {
		return b
	}
	if gz, ok := tryGzip(b); ok {
		return gz
	}
	return b
}

func tryGzip(raw []byte) ([]byte, bool) {
	var buf bytes.Buffer
	buf.Grow(len(ngzMagic) + len(raw)/3)
	buf.Write(ngzMagic)
	w := gzipWriterPool.Get().(*gzip.Writer)
	w.Reset(&buf)
	_, werr := w.Write(raw)
	cerr := w.Close()
	gzipWriterPool.Put(w)
	if werr != nil || cerr != nil || buf.Len() >= len(raw) {
		return nil, false
	}
	return buf.Bytes(), true
}

func decompressString(raw []byte) (string, error) {
	if len(raw) == 0 {
		return "", nil
	}
	b, err := decompressBytes(raw)
	if err != nil {
		return "", err
	}
	return string(b), nil
}

func decompressBytes(raw []byte) ([]byte, error) {
	if !bytes.HasPrefix(raw, ngzMagic) {
		return raw, nil
	}
	gr, err := gzip.NewReader(bytes.NewReader(raw[len(ngzMagic):]))
	if err != nil {
		return nil, err
	}
	defer gr.Close()
	out, err := io.ReadAll(io.LimitReader(gr, maxDecompressBytes+1))
	if err != nil {
		return nil, err
	}
	if len(out) > maxDecompressBytes {
		return nil, fmt.Errorf("compressed trace payload exceeds %d bytes", maxDecompressBytes)
	}
	return out, nil
}

// Formats a start time in UTC at fixed width for the started_at column.
func traceTime(t time.Time) string { return t.UTC().Format(traceStamp) }

// Decodes a stored record into a trace, naming the trace when the bytes are corrupt.
func unmarshalTrace(id string, record []byte) (*v1.Trace, error) {
	plain, err := decompressBytes(record)
	if err != nil {
		return nil, fmt.Errorf("trace %s record: %w", id, err)
	}
	t := &v1.Trace{}
	if err := proto.Unmarshal(plain, t); err != nil {
		return nil, fmt.Errorf("trace %s record: %w", id, err)
	}
	return t, nil
}
