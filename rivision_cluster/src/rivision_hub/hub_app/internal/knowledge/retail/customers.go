/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    customers.go
 * @Brief     :    Retail customer knowledge base - customer management and segmentation.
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
	"time"

	"github.com/google/uuid"
)

// =============================================================================
// Customer Segment Types
// =============================================================================

// CustomerSegment defines customer segmentation types.
type CustomerSegment string

const (
	SegmentVIP     CustomerSegment = "VIP"      // 高价值客户
	SegmentRegular CustomerSegment = "Regular"  // 普通客户
	SegmentNew     CustomerSegment = "New"      // 新客户
	SegmentPassive CustomerSegment = "Passive"  // 流失风险客户
)

// Customer represents a retail customer.
type Customer struct {
	ID              string            `json:"id"`
	Name            string            `json:"name"`
	Age             int               `json:"age"`
	Gender          string            `json:"gender"` // male/female/other
	Phone           string            `json:"phone"`
	Email           string            `json:"email"`
	Segment         CustomerSegment   `json:"segment"`
	Preferences     []string          `json:"preferences"`      // 偏好品类/品牌
	PurchaseHistory []PurchaseRecord  `json:"purchase_history"` // 购买历史
	Tags           []string          `json:"tags"`             // 客户标签
	TotalSpent     float64           `json:"total_spent"`      // 累计消费
	VisitCount     int               `json:"visit_count"`      // 到店次数
	LastVisitAt    int64             `json:"last_visit_at"`   // 最近到店时间
	Metadata       map[string]any    `json:"metadata"`
	CreatedAt      int64             `json:"created_at"`
	UpdatedAt      int64             `json:"updated_at"`
}

// PurchaseRecord represents a single purchase record.
type PurchaseRecord struct {
	ProductID   string  `json:"product_id"`
	ProductName string  `json:"product_name"`
	Amount      float64 `json:"amount"`
	Quantity    int     `json:"quantity"`
	Timestamp   int64   `json:"timestamp"`
	Channel     string  `json:"channel"` // online/offline
}

// CustomerStore defines the interface for customer persistence.
type CustomerStore interface {
	// Create creates a new customer.
	Create(c *Customer) error
	// Get retrieves a customer by ID.
	Get(id string) (*Customer, error)
	// GetByPhone retrieves a customer by phone number.
	GetByPhone(phone string) (*Customer, error)
	// Update updates an existing customer.
	Update(c *Customer) error
	// Delete deletes a customer by ID.
	Delete(id string) error
	// List returns all customers with optional filtering.
	List(segment string, limit, offset int) ([]*Customer, int, error)
	// Search searches customers by name or phone.
	Search(keyword string, limit int) ([]*Customer, error)
	// GetBySegment returns customers in a specific segment.
	GetBySegment(segment CustomerSegment, limit int) ([]*Customer, error)
	// AddPurchase adds a purchase record to customer history.
	AddPurchase(customerID string, record *PurchaseRecord) error
	// UpdateSegment updates customer segment based on behavior.
	UpdateSegment(id string, segment CustomerSegment) error
	// Init initializes the customer store schema.
	Init() error
}

// SQLiteCustomerStore implements CustomerStore using SQLite.
type SQLiteCustomerStore struct {
	db *sql.DB
}

// NewSQLiteCustomerStore creates a new SQLite-based customer store.
func NewSQLiteCustomerStore(db *sql.DB) *SQLiteCustomerStore {
	return &SQLiteCustomerStore{db: db}
}

// Init creates the customers table and indexes.
func (s *SQLiteCustomerStore) Init() error {
	schema := `
	CREATE TABLE IF NOT EXISTS retail_customers (
		id TEXT PRIMARY KEY,
		name TEXT NOT NULL,
		age INTEGER DEFAULT 0,
		gender TEXT DEFAULT '',
		phone TEXT UNIQUE,
		email TEXT DEFAULT '',
		segment TEXT DEFAULT 'New',
		preferences TEXT DEFAULT '[]',
		purchase_history TEXT DEFAULT '[]',
		tags TEXT DEFAULT '[]',
		total_spent REAL DEFAULT 0,
		visit_count INTEGER DEFAULT 0,
		last_visit_at INTEGER DEFAULT 0,
		metadata TEXT DEFAULT '{}',
		created_at INTEGER NOT NULL,
		updated_at INTEGER NOT NULL
	);
	
	CREATE INDEX IF NOT EXISTS idx_customers_segment ON retail_customers(segment);
	CREATE INDEX IF NOT EXISTS idx_customers_phone ON retail_customers(phone);
	CREATE INDEX IF NOT EXISTS idx_customers_total_spent ON retail_customers(total_spent);
	`
	if _, err := s.db.Exec(schema); err != nil {
		return fmt.Errorf("init customers table: %w", err)
	}
	return nil
}

// Create creates a new customer.
func (s *SQLiteCustomerStore) Create(c *Customer) error {
	now := time.Now().Unix()
	if c.ID == "" {
		c.ID = uuid.New().String()
	}
	if c.CreatedAt == 0 {
		c.CreatedAt = now
	}
	if c.UpdatedAt == 0 {
		c.UpdatedAt = now
	}
	if c.Preferences == nil {
		c.Preferences = []string{}
	}
	if c.PurchaseHistory == nil {
		c.PurchaseHistory = []PurchaseRecord{}
	}
	if c.Tags == nil {
		c.Tags = []string{}
	}
	if c.Metadata == nil {
		c.Metadata = make(map[string]any)
	}

	prefsJSON, _ := json.Marshal(c.Preferences)
	historyJSON, _ := json.Marshal(c.PurchaseHistory)
	tagsJSON, _ := json.Marshal(c.Tags)
	metadataJSON, _ := json.Marshal(c.Metadata)

	_, err := s.db.Exec(`
		INSERT INTO retail_customers (id, name, age, gender, phone, email, segment, preferences, purchase_history, tags, total_spent, visit_count, last_visit_at, metadata, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		c.ID, c.Name, c.Age, c.Gender, c.Phone, c.Email, string(c.Segment),
		string(prefsJSON), string(historyJSON), string(tagsJSON),
		c.TotalSpent, c.VisitCount, c.LastVisitAt,
		string(metadataJSON), c.CreatedAt, c.UpdatedAt)
	if err != nil {
		return fmt.Errorf("create customer: %w", err)
	}

	return nil
}

// Get retrieves a customer by ID.
func (s *SQLiteCustomerStore) Get(id string) (*Customer, error) {
	row := s.db.QueryRow(`
		SELECT id, name, age, gender, phone, email, segment, preferences, purchase_history, tags, total_spent, visit_count, last_visit_at, metadata, created_at, updated_at
		FROM retail_customers WHERE id = ?`, id)
	return s.scanCustomer(row)
}

// GetByPhone retrieves a customer by phone number.
func (s *SQLiteCustomerStore) GetByPhone(phone string) (*Customer, error) {
	row := s.db.QueryRow(`
		SELECT id, name, age, gender, phone, email, segment, preferences, purchase_history, tags, total_spent, visit_count, last_visit_at, metadata, created_at, updated_at
		FROM retail_customers WHERE phone = ?`, phone)
	return s.scanCustomer(row)
}

// Update updates an existing customer.
func (s *SQLiteCustomerStore) Update(c *Customer) error {
	c.UpdatedAt = time.Now().Unix()
	prefsJSON, _ := json.Marshal(c.Preferences)
	historyJSON, _ := json.Marshal(c.PurchaseHistory)
	tagsJSON, _ := json.Marshal(c.Tags)
	metadataJSON, _ := json.Marshal(c.Metadata)

	result, err := s.db.Exec(`
		UPDATE retail_customers SET
			name=?, age=?, gender=?, phone=?, email=?, segment=?,
			preferences=?, purchase_history=?, tags=?, total_spent=?,
			visit_count=?, last_visit_at=?, metadata=?, updated_at=?
		WHERE id=?`,
		c.Name, c.Age, c.Gender, c.Phone, c.Email, string(c.Segment),
		string(prefsJSON), string(historyJSON), string(tagsJSON),
		c.TotalSpent, c.VisitCount, c.LastVisitAt,
		string(metadataJSON), c.UpdatedAt, c.ID)
	if err != nil {
		return fmt.Errorf("update customer: %w", err)
	}

	affected, _ := result.RowsAffected()
	if affected == 0 {
		return fmt.Errorf("customer not found: %s", c.ID)
	}

	return nil
}

// Delete deletes a customer by ID.
func (s *SQLiteCustomerStore) Delete(id string) error {
	_, err := s.db.Exec(`DELETE FROM retail_customers WHERE id = ?`, id)
	return err
}

// List returns all customers with optional filtering.
func (s *SQLiteCustomerStore) List(segment string, limit, offset int) ([]*Customer, int, error) {
	if limit <= 0 {
		limit = 50
	}
	if offset < 0 {
		offset = 0
	}

	query := `SELECT id, name, age, gender, phone, email, segment, preferences, purchase_history, tags, total_spent, visit_count, last_visit_at, metadata, created_at, updated_at FROM retail_customers`
	countQuery := `SELECT COUNT(*) FROM retail_customers`
	args := []interface{}{}

	if segment != "" {
		query += ` WHERE segment = ?`
		countQuery += ` WHERE segment = ?`
		args = append(args, segment)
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

	var customers []*Customer
	for rows.Next() {
		c, err := s.scanCustomer(rows)
		if err != nil {
			continue
		}
		customers = append(customers, c)
	}

	return customers, total, nil
}

// Search searches customers by name or phone.
func (s *SQLiteCustomerStore) Search(keyword string, limit int) ([]*Customer, error) {
	if limit <= 0 {
		limit = 20
	}
	if keyword == "" {
		customers, _, err := s.List("", limit, 0)
		return customers, err
	}

	pattern := "%" + keyword + "%"
	query := `
		SELECT id, name, age, gender, phone, email, segment, preferences, purchase_history, tags, total_spent, visit_count, last_visit_at, metadata, created_at, updated_at
		FROM retail_customers
		WHERE name LIKE ? OR phone LIKE ? OR email LIKE ?
		ORDER BY created_at DESC
		LIMIT ?`

	rows, err := s.db.Query(query, pattern, pattern, pattern, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var customers []*Customer
	for rows.Next() {
		c, err := s.scanCustomer(rows)
		if err != nil {
			continue
		}
		customers = append(customers, c)
	}

	return customers, nil
}

// GetBySegment returns customers in a specific segment.
func (s *SQLiteCustomerStore) GetBySegment(segment CustomerSegment, limit int) ([]*Customer, error) {
	if limit <= 0 {
		limit = 100
	}

	query := `
		SELECT id, name, age, gender, phone, email, segment, preferences, purchase_history, tags, total_spent, visit_count, last_visit_at, metadata, created_at, updated_at
		FROM retail_customers
		WHERE segment = ?
		ORDER BY total_spent DESC
		LIMIT ?`

	rows, err := s.db.Query(query, string(segment), limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var customers []*Customer
	for rows.Next() {
		c, err := s.scanCustomer(rows)
		if err != nil {
			continue
		}
		customers = append(customers, c)
	}

	return customers, nil
}

// AddPurchase adds a purchase record to customer history.
func (s *SQLiteCustomerStore) AddPurchase(customerID string, record *PurchaseRecord) error {
	customer, err := s.Get(customerID)
	if err != nil {
		return err
	}
	if customer == nil {
		return fmt.Errorf("customer not found: %s", customerID)
	}

	// Add purchase record
	customer.PurchaseHistory = append(customer.PurchaseHistory, *record)

	// Update total spent and visit info
	customer.TotalSpent += record.Amount * float64(record.Quantity)
	customer.VisitCount++
	customer.LastVisitAt = time.Now().Unix()

	// Auto-update segment based on spending
	newSegment := CalculateSegment(customer.TotalSpent, customer.VisitCount)
	if newSegment != customer.Segment {
		customer.Segment = newSegment
	}

	return s.Update(customer)
}

// UpdateSegment updates customer segment based on behavior.
func (s *SQLiteCustomerStore) UpdateSegment(id string, segment CustomerSegment) error {
	_, err := s.db.Exec(`UPDATE retail_customers SET segment=?, updated_at=? WHERE id=?`,
		string(segment), time.Now().Unix(), id)
	return err
}

// scanCustomer scans a customer row.
func (s *SQLiteCustomerStore) scanCustomer(scanner interface{ Scan(...interface{}) error }) (*Customer, error) {
	var c Customer
	var segment string
	var prefsJSON, historyJSON, tagsJSON, metadataJSON sql.NullString

	err := scanner.Scan(&c.ID, &c.Name, &c.Age, &c.Gender, &c.Phone, &c.Email,
		&segment, &prefsJSON, &historyJSON, &tagsJSON,
		&c.TotalSpent, &c.VisitCount, &c.LastVisitAt,
		&metadataJSON, &c.CreatedAt, &c.UpdatedAt)
	if err != nil {
		return nil, err
	}

	c.Segment = CustomerSegment(segment)

	if prefsJSON.Valid && prefsJSON.String != "" {
		json.Unmarshal([]byte(prefsJSON.String), &c.Preferences)
	} else {
		c.Preferences = []string{}
	}

	if historyJSON.Valid && historyJSON.String != "" {
		json.Unmarshal([]byte(historyJSON.String), &c.PurchaseHistory)
	} else {
		c.PurchaseHistory = []PurchaseRecord{}
	}

	if tagsJSON.Valid && tagsJSON.String != "" {
		json.Unmarshal([]byte(tagsJSON.String), &c.Tags)
	} else {
		c.Tags = []string{}
	}

	if metadataJSON.Valid && metadataJSON.String != "" {
		json.Unmarshal([]byte(metadataJSON.String), &c.Metadata)
	} else {
		c.Metadata = make(map[string]any)
	}

	return &c, nil
}

// =============================================================================
// Customer Segmentation Logic
// =============================================================================

// CalculateSegment determines customer segment based on spending and visits.
func CalculateSegment(totalSpent float64, visitCount int) CustomerSegment {
	// VIP: 总消费 > 10000 或 到店 > 10 次且消费 > 5000
	if totalSpent > 10000 || (visitCount > 10 && totalSpent > 5000) {
		return SegmentVIP
	}

	// Passive: 30天未到店且消费 > 0
	// Note: This requires last_visit_at check, simplified here
	if totalSpent > 0 && visitCount == 1 && totalSpent < 500 {
		return SegmentPassive
	}

	// Regular: 消费 > 500 或 到店 > 3 次
	if totalSpent > 500 || visitCount > 3 {
		return SegmentRegular
	}

	// New: 默认新客户
	return SegmentNew
}

// SegmentSummary provides statistics for each segment.
type SegmentSummary struct {
	Segment   CustomerSegment `json:"segment"`
	Count     int             `json:"count"`
	AvgSpent  float64         `json:"avg_spent"`
	TotalSpent float64        `json:"total_spent"`
}

// GetSegmentSummary returns summary statistics for all segments.
func (s *SQLiteCustomerStore) GetSegmentSummary() ([]SegmentSummary, error) {
	query := `
		SELECT segment, COUNT(*) as count, AVG(total_spent) as avg_spent, SUM(total_spent) as total_spent
		FROM retail_customers
		GROUP BY segment`

	rows, err := s.db.Query(query)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var summaries []SegmentSummary
	for rows.Next() {
		var s SegmentSummary
		if err := rows.Scan(&s.Segment, &s.Count, &s.AvgSpent, &s.TotalSpent); err != nil {
			continue
		}
		summaries = append(summaries, s)
	}

	return summaries, nil
}

// AnalyzePurchasePatterns analyzes customer purchase patterns.
func (s *SQLiteCustomerStore) AnalyzePurchasePatterns(customerID string) (map[string]any, error) {
	customer, err := s.Get(customerID)
	if err != nil {
		return nil, err
	}
	if customer == nil {
		return nil, fmt.Errorf("customer not found")
	}

	result := map[string]any{
		"customer_id":   customerID,
		"total_orders":  len(customer.PurchaseHistory),
		"total_spent":   customer.TotalSpent,
		"avg_order_value": 0.0,
		"preferred_categories": []string{},
		"recent_products":     []string{},
	}

	if len(customer.PurchaseHistory) > 0 {
		var total float64
		categoryCount := make(map[string]int)

		for _, record := range customer.PurchaseHistory {
			total += record.Amount * float64(record.Quantity)
			if record.ProductName != "" {
				categories := extractCategoriesFromTags(record.ProductID)
				for _, cat := range categories {
					categoryCount[cat]++
				}
			}
		}

		result["avg_order_value"] = total / float64(len(customer.PurchaseHistory))

		// Find top categories
		var topCategories []string
		for cat := range categoryCount {
			topCategories = append(topCategories, cat)
		}
		result["preferred_categories"] = topCategories
	}

	return result, nil
}

// extractCategoriesFromTags extracts category info from product tags.
func extractCategoriesFromTags(productID string) []string {
	// Simplified - in real implementation, this would query the product store
	return []string{}
}

// =============================================================================
// Sample Data
// =============================================================================

// InitSampleCustomers initializes the store with sample customer data.
func (s *SQLiteCustomerStore) InitSampleCustomers() error {
	customers := []Customer{
		{
			Name:        "张三",
			Age:         35,
			Gender:      "male",
			Phone:       "13800138001",
			Email:       "zhangsan@example.com",
			Segment:     SegmentVIP,
			Preferences: []string{"手机", "电脑", "苹果"},
			Tags:        []string{"高消费", "苹果粉丝"},
			TotalSpent:  25800.00,
			VisitCount:  15,
			LastVisitAt: time.Now().AddDate(0, 0, -5).Unix(),
		},
		{
			Name:        "李四",
			Age:         28,
			Gender:      "female",
			Phone:       "13800138002",
			Email:       "lisi@example.com",
			Segment:     SegmentRegular,
			Preferences: []string{"配件", "耳机"},
			Tags:        []string{"数码爱好者"},
			TotalSpent:  3200.00,
			VisitCount:  5,
			LastVisitAt: time.Now().AddDate(0, 0, -10).Unix(),
		},
		{
			Name:        "王五",
			Age:         42,
			Gender:      "male",
			Phone:       "13800138003",
			Email:       "wangwu@example.com",
			Segment:     SegmentNew,
			Preferences: []string{"电器"},
			Tags:        []string{"新客户"},
			TotalSpent:  0,
			VisitCount:  1,
			LastVisitAt: time.Now().Unix(),
		},
	}

	for _, c := range customers {
		// Check if customer already exists
		existing, _ := s.GetByPhone(c.Phone)
		if existing != nil {
			continue
		}
		if err := s.Create(&c); err != nil {
			continue
		}
	}

	return nil
}
