package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"image"
	"image/jpeg"
	_ "image/png" // register PNG decoder
	"io"
	"log"
	"net/http"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5"
	xdraw "golang.org/x/image/draw"

	_ "golang.org/x/image/webp" // register WebP decoder (read-only)
)

const (
	// maxUploadBytes caps the inbound multipart body. A phone photo is a few MB;
	// 12 MB leaves headroom while bounding memory + what we store.
	maxUploadBytes = 12 << 20 // 12 MiB

	// maxFullDimension / maxThumbDimension bound the longest side of the stored
	// full image and the thumbnail. We re-encode to JPEG at these sizes so a
	// giant original never bloats the row or the wire.
	maxFullDimension  = 1600
	maxThumbDimension = 400

	fullJPEGQuality  = 82
	thumbJPEGQuality = 78
)

// handleAdminImages dispatches the image subpaths of /admin/products/{id}:
//
//	POST   /admin/products/{id}/images            → upload
//	POST   /admin/products/{id}/images/reorder    → reorder
//	DELETE /admin/products/{id}/images/{imageId}  → delete
func (s *server) handleAdminImages(w http.ResponseWriter, r *http.Request, productID int64, parts []string) {
	// parts = ["{id}", "images", ...]
	switch {
	case len(parts) == 2: // /images
		if r.Method != http.MethodPost {
			methodNotAllowed(w, http.MethodPost)
			return
		}
		s.uploadImage(w, r, productID)
	case len(parts) == 3 && parts[2] == "reorder":
		if r.Method != http.MethodPost {
			methodNotAllowed(w, http.MethodPost)
			return
		}
		s.reorderImages(w, r, productID)
	case len(parts) == 3: // /images/{imageId}
		imageID, err := strconv.ParseInt(parts[2], 10, 64)
		if err != nil || imageID <= 0 {
			writeError(w, http.StatusBadRequest, "invalid image id")
			return
		}
		if r.Method != http.MethodDelete {
			methodNotAllowed(w, http.MethodDelete)
			return
		}
		s.deleteImage(w, r, productID, imageID)
	default:
		writeError(w, http.StatusNotFound, "not found")
	}
}

func (s *server) uploadImage(w http.ResponseWriter, r *http.Request, productID int64) {
	// Confirm the product exists (and is live) before storing bytes against it.
	var exists bool
	if err := s.pool.QueryRow(r.Context(),
		`SELECT EXISTS (SELECT 1 FROM products WHERE id = $1 AND deleted = FALSE)`, productID,
	).Scan(&exists); err != nil {
		writeError(w, http.StatusInternalServerError, "upload failed")
		log.Printf("uploadImage exists: %v", err)
		return
	}
	if !exists {
		writeError(w, http.StatusNotFound, "product not found")
		return
	}

	// Cap the body, then pull the "image" file field out of the multipart form.
	r.Body = http.MaxBytesReader(w, r.Body, maxUploadBytes)
	if err := r.ParseMultipartForm(maxUploadBytes); err != nil {
		writeError(w, http.StatusRequestEntityTooLarge, "image too large or not a valid upload")
		return
	}
	file, _, err := r.FormFile("image")
	if err != nil {
		writeError(w, http.StatusBadRequest, "expected an 'image' file field")
		return
	}
	defer file.Close()

	raw, err := io.ReadAll(io.LimitReader(file, maxUploadBytes))
	if err != nil {
		writeError(w, http.StatusRequestEntityTooLarge, "image too large")
		return
	}

	// Decode (accepts JPEG/PNG/WebP) and re-encode both sizes to JPEG. This
	// normalizes format, strips metadata, and bounds the stored size.
	fullBytes, thumbBytes, err := processImage(raw)
	if err != nil {
		writeError(w, http.StatusBadRequest, "couldn't read that image — try a JPEG or PNG")
		log.Printf("uploadImage decode: %v", err)
		return
	}

	sum := sha256.Sum256(fullBytes)
	etag := hex.EncodeToString(sum[:])

	var id int64
	err = s.pool.QueryRow(r.Context(), `
		INSERT INTO product_images
			(product_id, content_type, bytes, thumb_bytes, thumb_content_type, etag, byte_size, position, updated_by)
		VALUES ($1, 'image/jpeg', $2, $3, 'image/jpeg', $4, $5,
			COALESCE((SELECT max(position) FROM product_images WHERE product_id = $1), 0) + 1, $6)
		RETURNING id
	`, productID, fullBytes, thumbBytes, etag, len(fullBytes), userEmail(r)).Scan(&id)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "upload failed")
		log.Printf("uploadImage insert: %v", err)
		return
	}
	s.touchProduct(r.Context(), productID, userEmail(r))
	writeJSON(w, http.StatusCreated, imageRef{ID: id, ETag: etag})
}

func (s *server) deleteImage(w http.ResponseWriter, r *http.Request, productID, imageID int64) {
	tag, err := s.pool.Exec(r.Context(), `
		UPDATE product_images SET deleted = TRUE, updated_at = now()
		WHERE id = $1 AND product_id = $2 AND deleted = FALSE
	`, imageID, productID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "delete failed")
		log.Printf("deleteImage: %v", err)
		return
	}
	if tag.RowsAffected() == 0 {
		writeError(w, http.StatusNotFound, "image not found")
		return
	}
	s.touchProduct(r.Context(), productID, userEmail(r))
	w.WriteHeader(http.StatusNoContent)
}

func (s *server) reorderImages(w http.ResponseWriter, r *http.Request, productID int64) {
	var body struct {
		IDs []int64 `json:"ids"`
	}
	if !decodeJSON(w, r, &body) {
		return
	}
	if len(body.IDs) == 0 {
		writeError(w, http.StatusBadRequest, "ids are required")
		return
	}
	tx, err := s.pool.Begin(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "reorder failed")
		log.Printf("reorderImages begin: %v", err)
		return
	}
	defer tx.Rollback(r.Context())
	batch := &pgx.Batch{}
	for i, id := range body.IDs {
		batch.Queue(`
			UPDATE product_images SET position = $2, updated_at = now()
			WHERE id = $1 AND product_id = $3 AND deleted = FALSE
		`, id, i, productID)
	}
	br := tx.SendBatch(r.Context(), batch)
	for range body.IDs {
		if _, err := br.Exec(); err != nil {
			br.Close()
			writeError(w, http.StatusInternalServerError, "reorder failed")
			log.Printf("reorderImages exec: %v", err)
			return
		}
	}
	if err := br.Close(); err != nil {
		writeError(w, http.StatusInternalServerError, "reorder failed")
		log.Printf("reorderImages close: %v", err)
		return
	}
	if err := tx.Commit(r.Context()); err != nil {
		writeError(w, http.StatusInternalServerError, "reorder failed")
		log.Printf("reorderImages commit: %v", err)
		return
	}
	p, err := s.queryAdminProduct(r.Context(), productID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "reload failed")
		return
	}
	writeJSON(w, http.StatusOK, p)
}

// serveImage handles the public GET of a product image (full or /thumb). It
// sets a long immutable cache and honors If-None-Match, since the URL carries
// the etag and the bytes never change for a given image id.
func (s *server) serveImage(w http.ResponseWriter, r *http.Request, parts []string) {
	// parts = ["{id}", "image", "{imageId}"] or [..., "thumb"]
	if r.Method != http.MethodGet {
		methodNotAllowed(w, http.MethodGet)
		return
	}
	productID, err := strconv.ParseInt(parts[0], 10, 64)
	if err != nil || productID <= 0 {
		writeError(w, http.StatusBadRequest, "invalid product id")
		return
	}
	imageID, err := strconv.ParseInt(parts[2], 10, 64)
	if err != nil || imageID <= 0 {
		writeError(w, http.StatusBadRequest, "invalid image id")
		return
	}
	wantThumb := len(parts) >= 4 && parts[3] == "thumb"

	var (
		data        []byte
		contentType string
		etag        string
	)
	col, ctCol := "bytes", "content_type"
	if wantThumb {
		col, ctCol = "thumb_bytes", "thumb_content_type"
	}
	err = s.pool.QueryRow(r.Context(), fmt.Sprintf(`
		SELECT %s, %s, etag FROM product_images
		WHERE id = $1 AND product_id = $2 AND deleted = FALSE
	`, col, ctCol), imageID, productID).Scan(&data, &contentType, &etag)
	if errors.Is(err, pgx.ErrNoRows) {
		http.NotFound(w, r)
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "image fetch failed")
		log.Printf("serveImage: %v", err)
		return
	}

	// The thumbnail shares the row etag; suffix it so the two URLs don't collide
	// in a shared cache.
	quoted := `"` + etag + `"`
	if wantThumb {
		quoted = `"` + etag + `-t"`
	}
	if match := r.Header.Get("If-None-Match"); match != "" && strings.Contains(match, quoted) {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("ETag", quoted)
	w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(data)
}

// ---- image processing ----

// processImage decodes raw image bytes (JPEG/PNG/WebP) and returns JPEG-encoded
// full-size and thumbnail versions, each bounded to their max dimension.
func processImage(raw []byte) (full, thumb []byte, err error) {
	src, _, err := image.Decode(bytes.NewReader(raw))
	if err != nil {
		return nil, nil, err
	}
	full, err = encodeBounded(src, maxFullDimension, fullJPEGQuality)
	if err != nil {
		return nil, nil, err
	}
	thumb, err = encodeBounded(src, maxThumbDimension, thumbJPEGQuality)
	if err != nil {
		return nil, nil, err
	}
	return full, thumb, nil
}

// encodeBounded downscales src so its longest side is <= maxDim (never upscales)
// and encodes it as JPEG at the given quality.
func encodeBounded(src image.Image, maxDim, quality int) ([]byte, error) {
	b := src.Bounds()
	w, h := b.Dx(), b.Dy()
	scaled := src
	if w > maxDim || h > maxDim {
		nw, nh := w, h
		if w >= h {
			nw = maxDim
			nh = int(float64(h) * float64(maxDim) / float64(w))
		} else {
			nh = maxDim
			nw = int(float64(w) * float64(maxDim) / float64(h))
		}
		if nw < 1 {
			nw = 1
		}
		if nh < 1 {
			nh = 1
		}
		dst := image.NewRGBA(image.Rect(0, 0, nw, nh))
		xdraw.CatmullRom.Scale(dst, dst.Bounds(), src, b, xdraw.Over, nil)
		scaled = dst
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, scaled, &jpeg.Options{Quality: quality}); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}
