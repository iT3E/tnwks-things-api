package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5"
)

// imageRef is the compact image descriptor embedded in a product payload —
// enough for the client to build the (immutable, long-cached) image URLs.
type imageRef struct {
	ID   int64  `json:"id"`
	ETag string `json:"etag"`
}

// Product is the public view of a catalog item.
type Product struct {
	ID          int64      `json:"id"`
	Name        string     `json:"name"`
	Description string     `json:"description"`
	PriceCents  int        `json:"priceCents"`
	Currency    string     `json:"currency"`
	MadeToOrder bool       `json:"madeToOrder"`
	InStock     bool       `json:"inStock"`
	Images      []imageRef `json:"images"`
}

// AdminProduct is the shopkeeper's view — adds the fields buyers never see.
type AdminProduct struct {
	Product
	Active    bool `json:"active"`
	QtyOnHand int  `json:"qtyOnHand"`
	Position  int  `json:"position"`
}

// ---- public ----

func (s *server) handlePublicProducts(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		methodNotAllowed(w, http.MethodGet)
		return
	}
	products, err := s.queryProducts(r.Context(), true)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "query failed")
		log.Printf("handlePublicProducts: %v", err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"products": products})
}

// handlePublicProductByID dispatches GET /products/{id} and the image subpaths
// /products/{id}/image/{imageId}[/thumb].
func (s *server) handlePublicProductByID(w http.ResponseWriter, r *http.Request) {
	rest := strings.TrimPrefix(r.URL.Path, "/products/")
	parts := strings.Split(rest, "/")

	// /products/{id}
	if len(parts) == 1 {
		id, err := strconv.ParseInt(parts[0], 10, 64)
		if err != nil || id <= 0 {
			writeError(w, http.StatusBadRequest, "invalid product id")
			return
		}
		if r.Method != http.MethodGet {
			methodNotAllowed(w, http.MethodGet)
			return
		}
		s.getPublicProduct(w, r, id)
		return
	}

	// /products/{id}/image/{imageId}[/thumb]
	if len(parts) >= 3 && parts[1] == "image" {
		s.serveImage(w, r, parts)
		return
	}

	writeError(w, http.StatusNotFound, "not found")
}

func (s *server) getPublicProduct(w http.ResponseWriter, r *http.Request, id int64) {
	p, err := s.queryProduct(r.Context(), id, true)
	if errors.Is(err, pgx.ErrNoRows) {
		writeError(w, http.StatusNotFound, "product not found")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "query failed")
		log.Printf("getPublicProduct: %v", err)
		return
	}
	writeJSON(w, http.StatusOK, p)
}

// ---- admin ----

func (s *server) handleAdminProducts(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		products, err := s.queryAdminProducts(r.Context())
		if err != nil {
			writeError(w, http.StatusInternalServerError, "query failed")
			log.Printf("handleAdminProducts list: %v", err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"products": products})
	case http.MethodPost:
		s.createProduct(w, r)
	default:
		methodNotAllowed(w, http.MethodGet, http.MethodPost)
	}
}

// handleAdminProductByID dispatches PATCH/DELETE /admin/products/{id} plus the
// image subpaths /admin/products/{id}/images[/{imageId}|/reorder].
func (s *server) handleAdminProductByID(w http.ResponseWriter, r *http.Request) {
	rest := strings.TrimPrefix(r.URL.Path, "/admin/products/")
	parts := strings.Split(rest, "/")

	id, err := strconv.ParseInt(parts[0], 10, 64)
	if err != nil || id <= 0 {
		writeError(w, http.StatusBadRequest, "invalid product id")
		return
	}

	// Image subpaths.
	if len(parts) >= 2 && parts[1] == "images" {
		s.handleAdminImages(w, r, id, parts)
		return
	}

	// /admin/products/{id}
	switch r.Method {
	case http.MethodPatch:
		s.patchProduct(w, r, id)
	case http.MethodDelete:
		s.deleteProduct(w, r, id)
	default:
		methodNotAllowed(w, http.MethodPatch, http.MethodDelete)
	}
}

func (s *server) createProduct(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Name        string `json:"name"`
		Description string `json:"description"`
		PriceCents  int    `json:"priceCents"`
		MadeToOrder bool   `json:"madeToOrder"`
		QtyOnHand   int    `json:"qtyOnHand"`
		Active      bool   `json:"active"`
	}
	if !decodeJSON(w, r, &body) {
		return
	}
	body.Name = strings.TrimSpace(body.Name)
	body.Description = strings.TrimSpace(body.Description)
	if body.Name == "" {
		writeError(w, http.StatusBadRequest, "name is required")
		return
	}
	if body.PriceCents < 0 {
		writeError(w, http.StatusBadRequest, "price must be zero or more")
		return
	}
	if body.QtyOnHand < 0 {
		body.QtyOnHand = 0
	}

	var id int64
	err := s.pool.QueryRow(r.Context(), `
		INSERT INTO products (name, description, price_cents, made_to_order, qty_on_hand, active, position, updated_by)
		VALUES ($1, $2, $3, $4, $5, $6, COALESCE((SELECT max(position) FROM products), 0) + 1, $7)
		RETURNING id
	`, body.Name, body.Description, body.PriceCents, body.MadeToOrder, body.QtyOnHand, body.Active, userEmail(r)).Scan(&id)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "insert failed")
		log.Printf("createProduct: %v", err)
		return
	}
	p, err := s.queryAdminProduct(r.Context(), id)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "insert failed")
		log.Printf("createProduct reload: %v", err)
		return
	}
	writeJSON(w, http.StatusCreated, p)
}

// patchProduct applies a partial update. Absent fields are left untouched via
// COALESCE, so concurrent edits to different fields don't clobber each other.
func (s *server) patchProduct(w http.ResponseWriter, r *http.Request, id int64) {
	var body struct {
		Name        *string `json:"name"`
		Description *string `json:"description"`
		PriceCents  *int    `json:"priceCents"`
		MadeToOrder *bool   `json:"madeToOrder"`
		QtyOnHand   *int    `json:"qtyOnHand"`
		Active      *bool   `json:"active"`
	}
	if !decodeJSON(w, r, &body) {
		return
	}
	if body.Name != nil {
		trimmed := strings.TrimSpace(*body.Name)
		if trimmed == "" {
			writeError(w, http.StatusBadRequest, "name cannot be empty")
			return
		}
		body.Name = &trimmed
	}
	if body.PriceCents != nil && *body.PriceCents < 0 {
		writeError(w, http.StatusBadRequest, "price must be zero or more")
		return
	}
	if body.QtyOnHand != nil && *body.QtyOnHand < 0 {
		writeError(w, http.StatusBadRequest, "quantity must be zero or more")
		return
	}

	tag, err := s.pool.Exec(r.Context(), `
		UPDATE products SET
			name          = COALESCE($2, name),
			description   = COALESCE($3, description),
			price_cents   = COALESCE($4, price_cents),
			made_to_order = COALESCE($5, made_to_order),
			qty_on_hand   = COALESCE($6, qty_on_hand),
			active        = COALESCE($7, active),
			updated_by    = $8,
			updated_at    = now()
		WHERE id = $1 AND deleted = FALSE
	`, id, body.Name, body.Description, body.PriceCents, body.MadeToOrder, body.QtyOnHand, body.Active, userEmail(r))
	if err != nil {
		writeError(w, http.StatusInternalServerError, "update failed")
		log.Printf("patchProduct: %v", err)
		return
	}
	if tag.RowsAffected() == 0 {
		writeError(w, http.StatusNotFound, "product not found")
		return
	}
	p, err := s.queryAdminProduct(r.Context(), id)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "reload failed")
		log.Printf("patchProduct reload: %v", err)
		return
	}
	writeJSON(w, http.StatusOK, p)
}

// deleteProduct soft-deletes the product and its images in one transaction.
func (s *server) deleteProduct(w http.ResponseWriter, r *http.Request, id int64) {
	tx, err := s.pool.Begin(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "delete failed")
		log.Printf("deleteProduct begin: %v", err)
		return
	}
	defer tx.Rollback(r.Context())

	email := userEmail(r)
	tag, err := tx.Exec(r.Context(), `
		UPDATE products SET deleted = TRUE, active = FALSE, updated_by = $2, updated_at = now()
		WHERE id = $1 AND deleted = FALSE
	`, id, email)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "delete failed")
		log.Printf("deleteProduct: %v", err)
		return
	}
	if tag.RowsAffected() == 0 {
		writeError(w, http.StatusNotFound, "product not found")
		return
	}
	if _, err := tx.Exec(r.Context(), `
		UPDATE product_images SET deleted = TRUE, updated_at = now()
		WHERE product_id = $1 AND deleted = FALSE
	`, id); err != nil {
		writeError(w, http.StatusInternalServerError, "delete failed")
		log.Printf("deleteProduct images: %v", err)
		return
	}
	if err := tx.Commit(r.Context()); err != nil {
		writeError(w, http.StatusInternalServerError, "delete failed")
		log.Printf("deleteProduct commit: %v", err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *server) handleAdminReorder(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		methodNotAllowed(w, http.MethodPost)
		return
	}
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
		log.Printf("reorder begin: %v", err)
		return
	}
	defer tx.Rollback(r.Context())

	email := userEmail(r)
	batch := &pgx.Batch{}
	for i, id := range body.IDs {
		batch.Queue(`
			UPDATE products SET position = $2, updated_by = $3, updated_at = now()
			WHERE id = $1 AND deleted = FALSE
		`, id, i, email)
	}
	br := tx.SendBatch(r.Context(), batch)
	for range body.IDs {
		if _, err := br.Exec(); err != nil {
			br.Close()
			writeError(w, http.StatusInternalServerError, "reorder failed")
			log.Printf("reorder exec: %v", err)
			return
		}
	}
	if err := br.Close(); err != nil {
		writeError(w, http.StatusInternalServerError, "reorder failed")
		log.Printf("reorder close: %v", err)
		return
	}
	if err := tx.Commit(r.Context()); err != nil {
		writeError(w, http.StatusInternalServerError, "reorder failed")
		log.Printf("reorder commit: %v", err)
		return
	}

	products, err := s.queryAdminProducts(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "reload failed")
		log.Printf("reorder reload: %v", err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"products": products})
}

// ---- queries ----

// queryProducts returns products for the public catalog (activeOnly) or all
// live products, each with its image refs. `inStock` = made-to-order OR qty>0.
func (s *server) queryProducts(ctx context.Context, activeOnly bool) ([]Product, error) {
	where := "deleted = FALSE"
	if activeOnly {
		where += " AND active = TRUE"
	}
	rows, err := s.pool.Query(ctx, fmt.Sprintf(`
		SELECT id, name, description, price_cents, currency, made_to_order, qty_on_hand
		FROM products WHERE %s ORDER BY position, id
	`, where))
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	products := make([]Product, 0, 32)
	ids := make([]int64, 0, 32)
	for rows.Next() {
		var p Product
		var qty int
		var made bool
		if err := rows.Scan(&p.ID, &p.Name, &p.Description, &p.PriceCents, &p.Currency, &made, &qty); err != nil {
			return nil, err
		}
		p.MadeToOrder = made
		p.InStock = made || qty > 0
		p.Images = []imageRef{}
		products = append(products, p)
		ids = append(ids, p.ID)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	images, err := s.imagesFor(ctx, ids)
	if err != nil {
		return nil, err
	}
	for i := range products {
		if refs, ok := images[products[i].ID]; ok {
			products[i].Images = refs
		}
	}
	return products, nil
}

func (s *server) queryProduct(ctx context.Context, id int64, activeOnly bool) (Product, error) {
	where := "id = $1 AND deleted = FALSE"
	if activeOnly {
		where += " AND active = TRUE"
	}
	var p Product
	var qty int
	var made bool
	err := s.pool.QueryRow(ctx, fmt.Sprintf(`
		SELECT id, name, description, price_cents, currency, made_to_order, qty_on_hand
		FROM products WHERE %s
	`, where), id).Scan(&p.ID, &p.Name, &p.Description, &p.PriceCents, &p.Currency, &made, &qty)
	if err != nil {
		return Product{}, err
	}
	p.MadeToOrder = made
	p.InStock = made || qty > 0
	refs, err := s.imagesFor(ctx, []int64{id})
	if err != nil {
		return Product{}, err
	}
	p.Images = refs[id]
	if p.Images == nil {
		p.Images = []imageRef{}
	}
	return p, nil
}

func (s *server) queryAdminProducts(ctx context.Context) ([]AdminProduct, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT id, name, description, price_cents, currency, made_to_order, qty_on_hand, active, position
		FROM products WHERE deleted = FALSE ORDER BY position, id
	`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	products := make([]AdminProduct, 0, 32)
	ids := make([]int64, 0, 32)
	for rows.Next() {
		var p AdminProduct
		if err := rows.Scan(&p.ID, &p.Name, &p.Description, &p.PriceCents, &p.Currency,
			&p.MadeToOrder, &p.QtyOnHand, &p.Active, &p.Position); err != nil {
			return nil, err
		}
		p.InStock = p.MadeToOrder || p.QtyOnHand > 0
		p.Images = []imageRef{}
		products = append(products, p)
		ids = append(ids, p.ID)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	images, err := s.imagesFor(ctx, ids)
	if err != nil {
		return nil, err
	}
	for i := range products {
		if refs, ok := images[products[i].ID]; ok {
			products[i].Images = refs
		}
	}
	return products, nil
}

func (s *server) queryAdminProduct(ctx context.Context, id int64) (AdminProduct, error) {
	var p AdminProduct
	err := s.pool.QueryRow(ctx, `
		SELECT id, name, description, price_cents, currency, made_to_order, qty_on_hand, active, position
		FROM products WHERE id = $1 AND deleted = FALSE
	`, id).Scan(&p.ID, &p.Name, &p.Description, &p.PriceCents, &p.Currency,
		&p.MadeToOrder, &p.QtyOnHand, &p.Active, &p.Position)
	if err != nil {
		return AdminProduct{}, err
	}
	p.InStock = p.MadeToOrder || p.QtyOnHand > 0
	refs, err := s.imagesFor(ctx, []int64{id})
	if err != nil {
		return AdminProduct{}, err
	}
	p.Images = refs[id]
	if p.Images == nil {
		p.Images = []imageRef{}
	}
	return p, nil
}

// imagesFor returns the live image refs for each product id, in display order.
func (s *server) imagesFor(ctx context.Context, ids []int64) (map[int64][]imageRef, error) {
	out := make(map[int64][]imageRef, len(ids))
	if len(ids) == 0 {
		return out, nil
	}
	rows, err := s.pool.Query(ctx, `
		SELECT product_id, id, etag
		FROM product_images
		WHERE product_id = ANY($1) AND deleted = FALSE
		ORDER BY position, id
	`, ids)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var pid int64
		var ref imageRef
		if err := rows.Scan(&pid, &ref.ID, &ref.ETag); err != nil {
			return nil, err
		}
		out[pid] = append(out[pid], ref)
	}
	return out, rows.Err()
}

// touchProduct bumps updated_at (used after image changes). Best-effort.
func (s *server) touchProduct(ctx context.Context, id int64, email string) {
	if _, err := s.pool.Exec(ctx, `
		UPDATE products SET updated_by = $2, updated_at = now() WHERE id = $1
	`, id, email); err != nil {
		log.Printf("touchProduct: %v", err)
	}
}
