// Package note owns note writes (row, blob, tags, backlinks) so the REST
// API and the AI tools change notes the same way.
package note

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"sajni/internal/db"
	"sajni/internal/storage"
)

// ErrNotFound is a note id that isn't the user's.
var ErrNotFound = errors.New("note not found")

// NormalizeFolder cleans a folder path ("/work//q2/" → "work/q2"): no empty,
// "." or ".." segments, and no backslashes.
func NormalizeFolder(p string) string {
	p = strings.Trim(p, "/")
	if p == "" {
		return ""
	}
	parts := strings.Split(p, "/")
	out := make([]string, 0, len(parts))
	for _, seg := range parts {
		seg = strings.TrimSpace(seg)
		if seg == "" || seg == "." || seg == ".." {
			continue
		}
		out = append(out, strings.ReplaceAll(seg, "\\", "_"))
	}
	return strings.Join(out, "/")
}

type CreateInput struct {
	UserID      string
	Title       string
	Folder      string
	Description string
	Content     string
}

type Created struct {
	ID      int64
	BlobKey string
}

func BlobKey(userID string, id int64) string {
	return fmt.Sprintf("user_%s/notes/%d.md", userID, id)
}

func Create(ctx context.Context, database *db.DB, store storage.Storage, in CreateInput) (Created, error) {
	tx, err := database.BeginTx(ctx, nil)
	if err != nil {
		return Created{}, fmt.Errorf("begin note create: %w", err)
	}
	defer tx.Rollback()

	var id int64
	if err := tx.QueryRowContext(ctx,
		`INSERT INTO notes (user_id, title, blob_key, folder, description) VALUES ($1,$2,'',$3,$4) RETURNING id`,
		in.UserID, in.Title, in.Folder, in.Description).Scan(&id); err != nil {
		return Created{}, fmt.Errorf("insert note: %w", err)
	}
	key := BlobKey(in.UserID, id)
	if err := store.Put(ctx, key, []byte(in.Content), "text/markdown"); err != nil {
		return Created{}, fmt.Errorf("store note %d: %w", id, err)
	}
	cleanup := true
	defer func() {
		if cleanup {
			_ = store.Delete(context.Background(), key)
		}
	}()
	if _, err := tx.ExecContext(ctx, `UPDATE notes SET blob_key=$1 WHERE id=$2 AND user_id=$3`, key, id, in.UserID); err != nil {
		return Created{}, fmt.Errorf("set note blob key: %w", err)
	}
	if err := db.SyncTags(ctx, tx, in.UserID, "note", id, in.Content); err != nil {
		return Created{}, fmt.Errorf("note %d tags: %w", id, err)
	}
	if err := db.SyncBacklinks(ctx, tx, in.UserID, "note", id, in.Content); err != nil {
		return Created{}, fmt.Errorf("note %d links: %w", id, err)
	}
	if err := tx.Commit(); err != nil {
		return Created{}, fmt.Errorf("commit note create: %w", err)
	}
	cleanup = false
	return Created{ID: id, BlobKey: key}, nil
}

// UpdateInput changes a note; a nil field is left as it is. Folder is
// normalised; Content replaces the whole text.
type UpdateInput struct {
	UserID      string
	ID          int64
	Title       *string
	Folder      *string
	Description *string
	Content     *string
}

// Updated is the note after an update.
type Updated struct {
	Title     string
	Folder    string
	UpdatedAt string
}

// Update changes a note's title, folder, summary and text. New text is
// stored first, then the row, its tags and its backlinks change together,
// so the note's #tags and [[links]] always match its text.
func Update(ctx context.Context, database *db.DB, store storage.Storage, in UpdateInput) (Updated, error) {
	var cur Updated
	var key, desc string
	err := database.QueryRowContext(ctx, `SELECT title, folder, description, blob_key FROM notes WHERE id=$1 AND user_id=$2`,
		in.ID, in.UserID).Scan(&cur.Title, &cur.Folder, &desc, &key)
	if errors.Is(err, sql.ErrNoRows) {
		return Updated{}, ErrNotFound
	}
	if err != nil {
		return Updated{}, fmt.Errorf("read note %d: %w", in.ID, err)
	}
	next := cur
	if in.Title != nil {
		next.Title = *in.Title
	}
	if in.Folder != nil {
		next.Folder = NormalizeFolder(*in.Folder)
	}
	if in.Description != nil {
		desc = *in.Description
	}
	changed := next.Title != cur.Title || next.Folder != cur.Folder || in.Description != nil || in.Content != nil
	if in.Content != nil {
		if key == "" {
			key = BlobKey(in.UserID, in.ID)
		}
		if err := store.Put(ctx, key, []byte(*in.Content), "text/markdown"); err != nil {
			return Updated{}, fmt.Errorf("store note %d: %w", in.ID, err)
		}
	}
	tx, err := database.BeginTx(ctx, nil)
	if err != nil {
		return Updated{}, fmt.Errorf("begin note update: %w", err)
	}
	defer tx.Rollback()
	set := `title=$3, folder=$4, description=$5, blob_key=$6`
	if changed {
		set += `, updated_at=NOW()`
	}
	if err := tx.QueryRowContext(ctx, `UPDATE notes SET `+set+` WHERE id=$1 AND user_id=$2 RETURNING updated_at`,
		in.ID, in.UserID, next.Title, next.Folder, desc, key).Scan(&next.UpdatedAt); err != nil {
		return Updated{}, fmt.Errorf("update note %d: %w", in.ID, err)
	}
	if in.Content != nil {
		if err := db.SyncTags(ctx, tx, in.UserID, "note", in.ID, *in.Content); err != nil {
			return Updated{}, fmt.Errorf("note %d tags: %w", in.ID, err)
		}
		if err := db.SyncBacklinks(ctx, tx, in.UserID, "note", in.ID, *in.Content); err != nil {
			return Updated{}, fmt.Errorf("note %d links: %w", in.ID, err)
		}
	}
	if err := tx.Commit(); err != nil {
		return Updated{}, fmt.Errorf("commit note update: %w", err)
	}
	return next, nil
}

// Text reads a note's Markdown ("" when it has none yet).
func Text(ctx context.Context, database *db.DB, store storage.Storage, userID string, id int64) (string, error) {
	var key string
	err := database.QueryRowContext(ctx, `SELECT blob_key FROM notes WHERE id=$1 AND user_id=$2`, id, userID).Scan(&key)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrNotFound
	}
	if err != nil || key == "" {
		return "", err
	}
	data, _, err := store.Get(ctx, key)
	if errors.Is(err, storage.ErrNotFound) {
		return "", nil
	}
	return string(data), err
}

// Append adds text to the end of a note, after a blank line.
func Append(ctx context.Context, database *db.DB, store storage.Storage, userID string, id int64, text string) (Updated, error) {
	old, err := Text(ctx, database, store, userID, id)
	if err != nil {
		return Updated{}, err
	}
	body := strings.TrimRight(old, "\n")
	if body != "" {
		body += "\n\n"
	}
	body += strings.Trim(text, "\n") + "\n"
	return Update(ctx, database, store, UpdateInput{UserID: userID, ID: id, Content: &body})
}
