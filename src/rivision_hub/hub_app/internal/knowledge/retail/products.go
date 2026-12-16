/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    products.go
 * @Brief     :    Retail product knowledge base - product management and search.
 *                  Part of Week 9-10 ToB Retail scenario (spec.md §17.2).
 * @History   :
 *    2026-10-10 Initial: Week 9 Retail Knowledge Base
 *------------------------------------------------------------------------------
 */

package retail

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
)

// =============================================================================
// Product Data Model
// =============================================================================

// Product represents a retail product in the knowledge base.
type Product struct {
	ID          string            `json:"id"`
	Name        string            `json:"name"`
	Category    string            `json:"category"`
	Price       float64           `json:"price"`
	Description string            `json:"description"`
	Tags        []string          `json:"tags"`
	ImageURL    string            `json:"image_url"`
	Stock       int               `json:"stock"`
	Metadata    map[string]any    `json:"metadata"`
	CreatedAt   int64             `json:"created_at"`
	UpdatedAt   int64             `json:"updated_at"`
}

// ProductStore defines the interface for product persistence.
type ProductStore interface {
	// Create creates a new product.
	Create(p *Product) error
	// Get retrieves a product by ID.
	Get(id string) (*Product, error)
	// Update updates an existing product.
	Update(p *Product) error
	// Delete deletes a product by ID.
	Delete(id string) error
	// List returns all products with optional filtering.
	List(category string, limit, offset int) ([]*Product, int, error)
	// Search searches products by name, category, or tags.
	Search(keyword string, limit int) ([]*Product, error)
	// GetByCategory returns products in a specific category.
	GetByCategory(category string, limit int) ([]*Product, error)
	// GetByTag returns products with a specific tag.
	GetByTag(tag string, limit int) ([]*Product, error)
	// Init initializes the product store schema.
	Init() error
}

// SQLiteProductStore implements ProductStore using SQLite.
type SQLiteProductStore struct {
	db *sql.DB
}

// NewSQLiteProductStore creates a new SQLite-based product store.
func NewSQLiteProductStore(db *sql.DB) *SQLiteProductStore {
	return &SQLiteProductStore{db: db}
}

// Init creates the products table and indexes.
func (s *SQLiteProductStore) Init() error {
	schema := `
	CREATE TABLE IF NOT EXISTS retail_products (
		id TEXT PRIMARY KEY,
		name TEXT NOT NULL,
		category TEXT NOT NULL,
		price REAL NOT NULL DEFAULT 0,
		description TEXT DEFAULT '',
		tags TEXT DEFAULT '[]',
		image_url TEXT DEFAULT '',
		stock INTEGER DEFAULT 0,
		metadata TEXT DEFAULT '{}',
		created_at INTEGER NOT NULL,
		updated_at INTEGER NOT NULL
	);
	
	CREATE INDEX IF NOT EXISTS idx_products_category ON retail_products(category);
	CREATE INDEX IF NOT EXISTS idx_products_name ON retail_products(name);
	`
	if _, err := s.db.Exec(schema); err != nil {
		return fmt.Errorf("init products table: %w", err)
	}

	// Try to create FTS virtual table (optional - may fail on some SQLite builds)
	ftsSchema := `
	CREATE VIRTUAL TABLE IF NOT EXISTS retail_products_fts USING fts5(
		name, category, description, tags,
		content='retail_products',
		content_rowid='rowid'
	);
	`
	// Ignore error - FTS is optional
	s.db.Exec(ftsSchema)

	return nil
}

// Create creates a new product.
func (s *SQLiteProductStore) Create(p *Product) error {
	now := time.Now().Unix()
	if p.ID == "" {
		p.ID = uuid.New().String()
	}
	if p.CreatedAt == 0 {
		p.CreatedAt = now
	}
	if p.UpdatedAt == 0 {
		p.UpdatedAt = now
	}
	if p.Tags == nil {
		p.Tags = []string{}
	}
	if p.Metadata == nil {
		p.Metadata = make(map[string]any)
	}

	tagsJSON, _ := json.Marshal(p.Tags)
	metadataJSON, _ := json.Marshal(p.Metadata)

	_, err := s.db.Exec(`
		INSERT INTO retail_products (id, name, category, price, description, tags, image_url, stock, metadata, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		p.ID, p.Name, p.Category, p.Price, p.Description, string(tagsJSON), p.ImageURL, p.Stock, string(metadataJSON), p.CreatedAt, p.UpdatedAt)
	if err != nil {
		return fmt.Errorf("create product: %w", err)
	}

	// Update FTS index
	s.db.Exec(`INSERT INTO retail_products_fts(rowid, name, category, description, tags)
		SELECT rowid, name, category, description, tags FROM retail_products WHERE id = ?`, p.ID)

	return nil
}

// Get retrieves a product by ID.
func (s *SQLiteProductStore) Get(id string) (*Product, error) {
	row := s.db.QueryRow(`
		SELECT id, name, category, price, description, tags, image_url, stock, metadata, created_at, updated_at
		FROM retail_products WHERE id = ?`, id)
	return s.scanProduct(row)
}

// Update updates an existing product.
func (s *SQLiteProductStore) Update(p *Product) error {
	p.UpdatedAt = time.Now().Unix()
	tagsJSON, _ := json.Marshal(p.Tags)
	metadataJSON, _ := json.Marshal(p.Metadata)

	result, err := s.db.Exec(`
		UPDATE retail_products SET
			name=?, category=?, price=?, description=?, tags=?, image_url=?, stock=?, metadata=?, updated_at=?
		WHERE id=?`,
		p.Name, p.Category, p.Price, p.Description, string(tagsJSON), p.ImageURL, p.Stock, string(metadataJSON), p.UpdatedAt, p.ID)
	if err != nil {
		return fmt.Errorf("update product: %w", err)
	}

	affected, _ := result.RowsAffected()
	if affected == 0 {
		return fmt.Errorf("product not found: %s", p.ID)
	}

	// Rebuild FTS for this product
	s.db.Exec(`DELETE FROM retail_products_fts WHERE rowid = (SELECT rowid FROM retail_products WHERE id = ?)`, p.ID)
	s.db.Exec(`INSERT INTO retail_products_fts(rowid, name, category, description, tags)
		SELECT rowid, name, category, description, tags FROM retail_products WHERE id = ?`, p.ID)

	return nil
}

// Delete deletes a product by ID.
func (s *SQLiteProductStore) Delete(id string) error {
	// Delete from FTS first
	s.db.Exec(`DELETE FROM retail_products_fts WHERE rowid = (SELECT rowid FROM retail_products WHERE id = ?)`, id)
	_, err := s.db.Exec(`DELETE FROM retail_products WHERE id = ?`, id)
	return err
}

// List returns all products with optional filtering.
func (s *SQLiteProductStore) List(category string, limit, offset int) ([]*Product, int, error) {
	if limit <= 0 {
		limit = 50
	}
	if offset < 0 {
		offset = 0
	}

	query := `SELECT id, name, category, price, description, tags, image_url, stock, metadata, created_at, updated_at FROM retail_products`
	countQuery := `SELECT COUNT(*) FROM retail_products`
	args := []interface{}{}

	if category != "" {
		query += ` WHERE category = ?`
		countQuery += ` WHERE category = ?`
		args = append(args, category)
	}

	var total int
	if err := s.db.QueryRow(countQuery, args...).Scan(&total); err != nil {
		return nil, 0, err
	}

	query += ` ORDER BY created_at DESC LIMIT ? OFFSET ?`
	args = append(args, limit, offset)

	rows, err := s.db.Query(query, args...)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()

	var products []*Product
	for rows.Next() {
		p, err := s.scanProduct(rows)
		if err != nil {
			continue
		}
		products = append(products, p)
	}

	return products, total, nil
}

// Search searches products by keyword.
func (s *SQLiteProductStore) Search(keyword string, limit int) ([]*Product, error) {
	if limit <= 0 {
		limit = 20
	}
	if keyword == "" {
		products, _, err := s.List("", limit, 0)
		return products, err
	}

	// Try FTS first, fall back to LIKE if not available
	results, err := s.searchWithFTS(keyword, limit)
	if err == nil && len(results) > 0 {
		return results, nil
	}

	// Fallback to LIKE search
	return s.searchFallback(keyword, limit)
}

// searchWithFTS attempts FTS5 search (optional feature).
func (s *SQLiteProductStore) searchWithFTS(keyword string, limit int) ([]*Product, error) {
	// Escape FTS special characters and add prefix matching
	escaped := strings.ReplaceAll(keyword, "\"", "\"\"")
	query := `
		SELECT p.id, p.name, p.category, p.price, p.description, p.tags, p.image_url, p.stock, p.metadata, p.created_at, p.updated_at
		FROM retail_products p
		INNER JOIN retail_products_fts fts ON p.rowid = fts.rowid
		WHERE retail_products_fts MATCH ?
		ORDER BY rank
		LIMIT ?`

	rows, err := s.db.Query(query, "\""+escaped+"\"*", limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var products []*Product
	for rows.Next() {
		p, err := s.scanProduct(rows)
		if err != nil {
			continue
		}
		products = append(products, p)
	}

	return products, nil
}

// searchFallback performs a LIKE-based search when FTS is unavailable.
func (s *SQLiteProductStore) searchFallback(keyword string, limit int) ([]*Product, error) {
	pattern := "%" + keyword + "%"
	query := `
		SELECT id, name, category, price, description, tags, image_url, stock, metadata, created_at, updated_at
		FROM retail_products
		WHERE name LIKE ? OR category LIKE ? OR description LIKE ?
		ORDER BY created_at DESC
		LIMIT ?`

	rows, err := s.db.Query(query, pattern, pattern, pattern, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var products []*Product
	for rows.Next() {
		p, err := s.scanProduct(rows)
		if err != nil {
			continue
		}
		products = append(products, p)
	}

	return products, nil
}

// GetByCategory returns products in a specific category.
func (s *SQLiteProductStore) GetByCategory(category string, limit int) ([]*Product, error) {
	if limit <= 0 {
		limit = 20
	}

	query := `
		SELECT id, name, category, price, description, tags, image_url, stock, metadata, created_at, updated_at
		FROM retail_products
		WHERE category = ?
		ORDER BY created_at DESC
		LIMIT ?`

	rows, err := s.db.Query(query, category, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var products []*Product
	for rows.Next() {
		p, err := s.scanProduct(rows)
		if err != nil {
			continue
		}
		products = append(products, p)
	}

	return products, nil
}

// GetByTag returns products with a specific tag.
func (s *SQLiteProductStore) GetByTag(tag string, limit int) ([]*Product, error) {
	if limit <= 0 {
		limit = 20
	}

	pattern := "%\"" + tag + "\"%"
	query := `
		SELECT id, name, category, price, description, tags, image_url, stock, metadata, created_at, updated_at
		FROM retail_products
		WHERE tags LIKE ?
		ORDER BY created_at DESC
		LIMIT ?`

	rows, err := s.db.Query(query, pattern, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var products []*Product
	for rows.Next() {
		p, err := s.scanProduct(rows)
		if err != nil {
			continue
		}
		products = append(products, p)
	}

	return products, nil
}

// scanProduct scans a product row.
func (s *SQLiteProductStore) scanProduct(scanner interface{ Scan(...interface{}) error }) (*Product, error) {
	var p Product
	var tagsJSON, metadataJSON sql.NullString

	err := scanner.Scan(&p.ID, &p.Name, &p.Category, &p.Price, &p.Description,
		&tagsJSON, &p.ImageURL, &p.Stock, &metadataJSON, &p.CreatedAt, &p.UpdatedAt)
	if err != nil {
		return nil, err
	}

	if tagsJSON.Valid && tagsJSON.String != "" {
		json.Unmarshal([]byte(tagsJSON.String), &p.Tags)
	} else {
		p.Tags = []string{}
	}

	if metadataJSON.Valid && metadataJSON.String != "" {
		json.Unmarshal([]byte(metadataJSON.String), &p.Metadata)
	} else {
		p.Metadata = make(map[string]any)
	}

	return &p, nil
}

// =============================================================================
// Sample Data
// =============================================================================

// InitSampleProducts initializes the store with sample product data.
func (s *SQLiteProductStore) InitSampleProducts() error {
	products := []Product{
		{
			Name:        "iPhone 15 Pro",
			Category:    "手机",
			Price:       7999.00,
			Description: "苹果最新旗舰手机，搭载A17 Pro芯片",
			Tags:        []string{"手机", "苹果", "旗舰", "5G"},
			Stock:       50,
			ImageURL:    "/images/products/iphone15pro.jpg",
		},
		{
			Name:        "MacBook Pro 14寸",
			Category:    "电脑",
			Price:       15999.00,
			Description: "M3 Pro芯片，专业级笔记本电脑",
			Tags:        []string{"电脑", "苹果", "笔记本", "办公"},
			Stock:       30,
			ImageURL:    "/images/products/macbookpro14.jpg",
		},
		{
			Name:        "AirPods Pro 2",
			Category:    "配件",
			Price:       1899.00,
			Description: "主动降噪无线耳机",
			Tags:        []string{"耳机", "苹果", "降噪", "无线"},
			Stock:       100,
			ImageURL:    "/images/products/airpods.jpg",
		},
		{
			Name:        "小米14 Ultra",
			Category:    "手机",
			Price:       5999.00,
			Description: "小米旗舰手机，徕卡光学镜头",
			Tags:        []string{"手机", "小米", "旗舰", "拍照"},
			Stock:       80,
			ImageURL:    "/images/products/xiaomi14.jpg",
		},
		{
			Name:        "戴森吹风机",
			Category:    "电器",
			Price:       2990.00,
			Description: "高速吹风机，快速干发护发",
			Tags:        []string{"电器", "吹风机", "护发", "高端"},
			Stock:       40,
			ImageURL:    "/images/products/dyson.jpg",
		},
	}

	for _, p := range products {
		// Check if product already exists
		existing, _ := s.GetByCategory(p.Category, 100)
		found := false
		for _, ep := range existing {
			if ep.Name == p.Name {
				found = true
				break
			}
		}
		if !found {
			if err := s.Create(&p); err != nil {
				continue // Skip duplicates
			}
		}
	}

	return nil
}
