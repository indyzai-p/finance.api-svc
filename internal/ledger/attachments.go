package ledger

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
)

// MaxAttachment is the largest file a record can carry.
const MaxAttachment = 2 << 20

var owners = map[string]string{"document": "fin_documents WHERE document_id", "payment": "fin_payments WHERE payment_id", "party": "fin_parties WHERE party_id"}

var fileTypes = []string{"application/pdf", "image/png", "image/jpeg", "text/plain", "text/csv"}

// Attachment is a file kept, encrypted, with a record. Data is base64 and only set on upload and download.
type Attachment struct {
	ID          string `json:"id"`
	OwnerType   string `json:"ownerType"`
	OwnerID     string `json:"ownerId"`
	FileName    string `json:"fileName"`
	ContentType string `json:"contentType"`
	Size        int64  `json:"size"`
	SHA256      string `json:"sha256"`
	Data        string `json:"data,omitempty"`
}

// Attach stores a file.
func (l *Ledger) Attach(ctx context.Context, org Organization, a Actor, in Attachment) (Attachment, error) {
	in.OwnerID = strings.ToLower(in.OwnerID)
	if err := text(&in.FileName, "file name", 180); err != nil {
		return in, err
	}
	raw, err := base64.StdEncoding.DecodeString(in.Data)
	if err != nil || len(raw) == 0 || len(raw) > MaxAttachment {
		return in, Invalid("attach a file of at most 2 MB")
	}
	// The type comes from the content, not from the caller.
	detected, _, _ := strings.Cut(http.DetectContentType(raw), ";")
	if detected == "text/plain" && strings.HasSuffix(strings.ToLower(in.FileName), ".csv") {
		detected = "text/csv"
	}
	if !slices.Contains(fileTypes, detected) {
		return in, Invalid("only PDF, PNG, JPEG, CSV and text files can be attached")
	}
	if in.FileName == "" || strings.ContainsAny(in.FileName, "/\\\r\n\"") || owners[in.OwnerType] == "" {
		return in, Invalid("invalid attachment")
	}
	in.ID, in.ContentType, in.Size, in.SHA256, in.Data = newID(), detected, int64(len(raw)), fmt.Sprintf("%x", sha256.Sum256(raw)), ""
	err = l.change(ctx, org, func(tx *sql.Tx) error {
		n, err := l.count(ctx, tx, "SELECT COUNT(*) FROM "+owners[in.OwnerType]+"=? AND organization_id=?", in.OwnerID, org.ID)
		if err != nil {
			return err
		}
		if n == 0 {
			return ErrNotFound
		}
		if err := l.exec(ctx, tx, "INSERT INTO fin_attachments(attachment_id,organization_id,owner_type,owner_id,file_name,content_type,size_bytes,sha256,content,created_by) VALUES(?,?,?,?,?,?,?,?,?,?)",
			in.ID, org.ID, in.OwnerType, in.OwnerID, in.FileName, in.ContentType, in.Size, in.SHA256, l.Keys.Seal(raw, "fin_attachments", org.ID, in.ID), a.ID); err != nil {
			return err
		}
		return l.audit(ctx, tx, org, a, "attach", in.OwnerType, in.OwnerID, nil, in)
	})
	return in, err
}

// Attachments lists the files of one record.
func (l *Ledger) Attachments(ctx context.Context, org Organization, owner string) ([]Attachment, error) {
	out := []Attachment{}
	err := l.query(ctx, l.Store, "SELECT attachment_id,owner_type,owner_id,file_name,content_type,size_bytes,sha256 FROM fin_attachments WHERE organization_id=? AND owner_id=? ORDER BY created_at", []any{org.ID, strings.ToLower(owner)}, func(rows *sql.Rows) error {
		var v Attachment
		err := rows.Scan(&v.ID, &v.OwnerType, &v.OwnerID, &v.FileName, &v.ContentType, &v.Size, &v.SHA256)
		out = append(out, v)
		return err
	})
	return out, err
}

// AttachmentOwner is the record a file belongs to.
func (l *Ledger) AttachmentOwner(ctx context.Context, org Organization, id string) (string, error) {
	var owner string
	err := l.Store.QueryRowContext(ctx, l.Store.SQL("SELECT owner_id FROM fin_attachments WHERE organization_id=? AND attachment_id=?"), org.ID, strings.ToLower(id)).Scan(&owner)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrNotFound
	}
	return owner, err
}

// Download returns one file and logs that it was taken.
func (l *Ledger) Download(ctx context.Context, org Organization, a Actor, id string) (Attachment, error) {
	var v Attachment
	var content string
	err := l.Store.QueryRowContext(ctx, l.Store.SQL("SELECT attachment_id,owner_type,owner_id,file_name,content_type,size_bytes,sha256,content FROM fin_attachments WHERE organization_id=? AND attachment_id=?"), org.ID, strings.ToLower(id)).
		Scan(&v.ID, &v.OwnerType, &v.OwnerID, &v.FileName, &v.ContentType, &v.Size, &v.SHA256, &content)
	if errors.Is(err, sql.ErrNoRows) {
		return v, ErrNotFound
	}
	if err != nil {
		return v, err
	}
	if l.Keys == nil {
		return v, errors.New("encryption keys are not configured")
	}
	raw, err := l.Keys.Open(content, "fin_attachments", org.ID, v.ID)
	if err != nil {
		return v, err
	}
	v.Data = base64.StdEncoding.EncodeToString(raw)
	return v, l.Record(ctx, org, a, "download", "attachment", v.ID, nil)
}
