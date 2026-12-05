package protectedstore

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/shadwayhq/shadway-runtime/protecteddata"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/ids"
)

// defaultBlobChunkSize is the plaintext bytes per sealed chunk. 256 KiB keeps a
// single chunk's ciphertext a reasonable row while bounding how much plaintext is
// in memory at once during open.
const defaultBlobChunkSize = 256 << 10

// BlobMeta is the operational metadata of one protected blob version. Like
// ValueMeta it never carries the bytes or the sealed manifest.
type BlobMeta struct {
	ID          string
	OrgID       string
	Mode        string
	SubjectID   string
	SlotID      string
	SlotKey     string
	Version     int
	Kind        protecteddata.Kind
	Class       protecteddata.DataClass
	Exposure    protecteddata.Exposure
	ContentType string
	Size        int64
	CreatedAt   time.Time
}

// PutBlobParams stores a protected file under a subject's slot. Plaintext is the
// whole file; the store chunks and seals it under one data key. ContentType is
// operational metadata (image/jpeg), never a projection of the bytes.
type PutBlobParams struct {
	OrgID       string
	Mode        string
	SubjectID   string
	SlotKey     protecteddata.SlotKey
	Kind        protecteddata.Kind
	ContentType string
	Plaintext   []byte
	ActorID     string
	VerifiedAt  time.Time
	ExpiresAt   time.Time
}

// PutBlob seals a file into ordered chunks under a fresh data key and stores the
// authenticated manifest with the blob row and the sealed chunks in
// protected.blob_chunks. Every put is a new version and repoints the slot, the
// same as PutValue. class and exposure come from the kind's default policy.
func (s *Store) PutBlob(ctx context.Context, p PutBlobParams) (BlobMeta, error) {
	if len(p.Plaintext) == 0 {
		return BlobMeta{}, errors.New("protectedstore: blob plaintext is empty")
	}
	policy := protecteddata.DefaultPolicy(p.Kind)
	blobID := ids.New("pblb")

	aad := BlobAAD{Org: p.OrgID, Mode: p.Mode, SubjectID: p.SubjectID, BlobID: blobID, Kind: p.Kind}
	sealed, err := SealBlob(ctx, s.kp, aad, defaultBlobChunkSize, p.Plaintext)
	if err != nil {
		return BlobMeta{}, err
	}

	meta := BlobMeta{
		ID: blobID, OrgID: p.OrgID, Mode: p.Mode, SubjectID: p.SubjectID,
		Version: 1, Kind: p.Kind, Class: policy.Class, Exposure: policy.Exposure,
		ContentType: p.ContentType, Size: int64(len(p.Plaintext)),
	}
	err = s.tx(ctx, func(tx pgx.Tx) error {
		now := s.now()
		var slotID string
		var prevCurrent *string
		if err := tx.QueryRow(ctx, `
			insert into protected.slots (id, subject_id, mode, key, created_at, updated_at)
			values ($1, $2, $3, $4, $5, $5)
			on conflict (subject_id, mode, key) do update set updated_at = $5
			returning id, current_value_id`,
			ids.New("pslt"), p.SubjectID, p.Mode, p.SlotKey.String(), now,
		).Scan(&slotID, &prevCurrent); err != nil {
			return fmt.Errorf("upsert slot: %w", err)
		}

		var version int
		if err := tx.QueryRow(ctx,
			`select coalesce(max(version), 0) + 1 from protected.blobs where slot_id = $1`,
			slotID,
		).Scan(&version); err != nil {
			return fmt.Errorf("next version: %w", err)
		}

		if _, err := tx.Exec(ctx, `
			insert into protected.blobs (
				id, org_id, mode, subject_id, slot_id, version, kind, class, exposure,
				content_type, size, manifest, nonce_prefix, key_provider, kek_id, kek_version, wrapped_dek,
				verified_at, expires_at, created_at)
			values ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17,$18,$19,$20)`,
			blobID, p.OrgID, p.Mode, p.SubjectID, slotID, version,
			string(p.Kind), string(policy.Class), string(policy.Exposure),
			p.ContentType, meta.Size, sealed.Manifest, sealed.NoncePrefix,
			sealed.DEK.Provider, sealed.DEK.KEKID, sealed.DEK.KEKVersion, sealed.DEK.Wrapped,
			nullTime(p.VerifiedAt), nullTime(p.ExpiresAt), now,
		); err != nil {
			return fmt.Errorf("insert blob: %w", err)
		}
		for i, chunk := range sealed.Chunks {
			if _, err := tx.Exec(ctx,
				`insert into protected.blob_chunks (blob_id, chunk_index, ciphertext) values ($1, $2, $3)`,
				blobID, i, chunk,
			); err != nil {
				return fmt.Errorf("insert chunk %d: %w", i, err)
			}
		}

		if prevCurrent != nil {
			if _, err := tx.Exec(ctx,
				`update protected.blobs set superseded_by = $1 where id = $2`, blobID, *prevCurrent,
			); err != nil {
				return fmt.Errorf("supersede previous: %w", err)
			}
		}
		if _, err := tx.Exec(ctx,
			`update protected.slots set current_value_id = null, updated_at = $1 where id = $2`,
			now, slotID,
		); err != nil {
			// A blob slot does not point at a values row, so its current_value_id
			// stays null; the update only refreshes updated_at.
			return fmt.Errorf("touch slot: %w", err)
		}
		if _, err := tx.Exec(ctx, `
			insert into protected.access_events (org_id, mode, subject_id, blob_id, event, actor_id, created_at)
			values ($1, $2, $3, $4, $5, $6, now())`,
			p.OrgID, p.Mode, p.SubjectID, blobID, "created", p.ActorID,
		); err != nil {
			return fmt.Errorf("record access event: %w", err)
		}

		meta.SlotID, meta.SlotKey, meta.Version, meta.CreatedAt = slotID, p.SlotKey.String(), version, now
		return nil
	})
	if err != nil {
		return BlobMeta{}, err
	}
	return meta, nil
}

// openBlob recovers a blob's plaintext. Like openValue it is unexported: only the
// broker (P8) reads blob bytes. It loads the manifest, key columns, and ordered
// chunks, rebuilds the blob AAD from the stored identity, and opens the whole
// blob, which verifies the manifest and every chunk in order.
func (s *Store) openBlob(ctx context.Context, blobID string) ([]byte, error) {
	var (
		aad     BlobAAD
		sealed  SealedBlob
		wrapped WrappedDEK
	)
	err := s.pool.QueryRow(ctx, `
		select org_id, mode, subject_id, id, kind,
		       manifest, nonce_prefix, key_provider, kek_id, kek_version, wrapped_dek
		from protected.blobs where id = $1`,
		blobID,
	).Scan(&aad.Org, &aad.Mode, &aad.SubjectID, &aad.BlobID, &aad.Kind,
		&sealed.Manifest, &sealed.NoncePrefix, &wrapped.Provider, &wrapped.KEKID, &wrapped.KEKVersion, &wrapped.Wrapped)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, fmt.Errorf("protectedstore: open blob %s: not found", blobID)
	}
	if err != nil {
		return nil, fmt.Errorf("protectedstore: load blob: %w", err)
	}
	if wrapped.Wrapped == nil {
		return nil, fmt.Errorf("protectedstore: open blob %s: crypto-erased", blobID)
	}
	sealed.DEK = wrapped

	rows, err := s.pool.Query(ctx,
		`select ciphertext from protected.blob_chunks where blob_id = $1 order by chunk_index`, blobID,
	)
	if err != nil {
		return nil, fmt.Errorf("protectedstore: load chunks: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var chunk []byte
		if err := rows.Scan(&chunk); err != nil {
			return nil, fmt.Errorf("protectedstore: scan chunk: %w", err)
		}
		sealed.Chunks = append(sealed.Chunks, chunk)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("protectedstore: iterate chunks: %w", err)
	}
	// The clear nonce prefix the reader needs lives in the manifest, which
	// OpenBlob authenticates before use; the manifest's own AAD binds it to this
	// blob's identity, so a swapped manifest fails to open. Recover the prefix by
	// opening the blob with the sealed manifest carrying it.
	return OpenBlob(ctx, s.kp, aad, sealed)
}
