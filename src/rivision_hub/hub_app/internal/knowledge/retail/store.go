/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    store.go
 * @Brief     :    RetailKnowledge - aggregates Products, Customers, and Matches.
 *                  Part of Week 9-10 ToB Retail scenario (spec.md §17.2).
 * @History   :
 *    2026-10-10 Initial: Week 9 Retail Knowledge Base
 *------------------------------------------------------------------------------
 */

package retail

import (
	"database/sql"
	"fmt"
	"log/slog"
)

// RetailKnowledge aggregates all retail knowledge base components.
type RetailKnowledge struct {
	DB            *sql.DB
	productStore  ProductStore
	customerStore CustomerStore
	matchEngine   *MatchEngine
	logger        *slog.Logger
}

// NewRetailKnowledge creates a new RetailKnowledge instance.
func NewRetailKnowledge(db *sql.DB, logger *slog.Logger) *RetailKnowledge {
	rk := &RetailKnowledge{
		DB:     db,
		logger: logger,
	}

	// Initialize stores
	rk.productStore = NewSQLiteProductStore(db)
	rk.customerStore = NewSQLiteCustomerStore(db)

	// Initialize match engine
	rk.matchEngine = NewMatchEngine(rk.productStore, rk.customerStore)
	rk.matchEngine.InitDefaultRules()

	return rk
}

// Init initializes the retail knowledge base schema and sample data.
func (rk *RetailKnowledge) Init() error {
	if rk.logger != nil {
		rk.logger.Info("initializing retail knowledge base")
	}

	// Initialize product store
	if err := rk.productStore.Init(); err != nil {
		return fmt.Errorf("init product store: %w", err)
	}

	// Initialize customer store
	if err := rk.customerStore.Init(); err != nil {
		return fmt.Errorf("init customer store: %w", err)
	}

	// Initialize sample data (optional, for demo)
	if err := rk.initSampleData(); err != nil {
		if rk.logger != nil {
			rk.logger.Warn("failed to init sample data", "error", err)
		}
	}

	if rk.logger != nil {
		rk.logger.Info("retail knowledge base initialized")
	}

	return nil
}

// initSampleData initializes sample products and customers.
func (rk *RetailKnowledge) initSampleData() error {
	// Check if data already exists
	products, _, err := rk.productStore.List("", 1, 0)
	if err == nil && len(products) > 0 {
		// Data already exists
		return nil
	}

	// Initialize sample products
	if productStore, ok := rk.productStore.(*SQLiteProductStore); ok {
		if err := productStore.InitSampleProducts(); err != nil {
			return fmt.Errorf("init sample products: %w", err)
		}
	}

	// Initialize sample customers
	if customerStore, ok := rk.customerStore.(*SQLiteCustomerStore); ok {
		if err := customerStore.InitSampleCustomers(); err != nil {
			return fmt.Errorf("init sample customers: %w", err)
		}
	}

	if rk.logger != nil {
		rk.logger.Info("sample data initialized")
	}

	return nil
}

// SetLLMClient sets the LLM client for enhanced matching.
func (rk *RetailKnowledge) SetLLMClient(client interface {
	ChatCompletion(prompt string) (string, error)
}) {
	rk.matchEngine.SetLLMClient(client)
}

// ProductStore returns the product store.
func (rk *RetailKnowledge) ProductStore() ProductStore {
	return rk.productStore
}

// CustomerStore returns the customer store.
func (rk *RetailKnowledge) CustomerStore() CustomerStore {
	return rk.customerStore
}

// MatchEngine returns the match engine.
func (rk *RetailKnowledge) MatchEngine() *MatchEngine {
	return rk.matchEngine
}

// GetProduct retrieves a product by ID.
func (rk *RetailKnowledge) GetProduct(id string) (*Product, error) {
	return rk.productStore.Get(id)
}

// SearchProducts searches products by keyword.
func (rk *RetailKnowledge) SearchProducts(keyword string, limit int) ([]*Product, error) {
	return rk.productStore.Search(keyword, limit)
}

// GetCustomer retrieves a customer by ID.
func (rk *RetailKnowledge) GetCustomer(id string) (*Customer, error) {
	return rk.customerStore.Get(id)
}

// GetCustomerByPhone retrieves a customer by phone.
func (rk *RetailKnowledge) GetCustomerByPhone(phone string) (*Customer, error) {
	return rk.customerStore.GetByPhone(phone)
}

// RecommendProducts recommends products for a customer.
func (rk *RetailKnowledge) RecommendProducts(customerID string, limit int) ([]MatchScore, error) {
	customer, err := rk.customerStore.Get(customerID)
	if err != nil {
		return nil, err
	}
	if customer == nil {
		return nil, fmt.Errorf("customer not found")
	}

	return rk.matchEngine.MatchForCustomer(customer, limit)
}

// FindSimilarProducts finds similar products.
func (rk *RetailKnowledge) FindSimilarProducts(productID string, limit int) ([]*Product, error) {
	return rk.matchEngine.FindSimilarProducts(productID, limit)
}

// SegmentStats returns customer segment statistics.
func (rk *RetailKnowledge) SegmentStats() ([]SegmentSummary, error) {
	if customerStore, ok := rk.customerStore.(*SQLiteCustomerStore); ok {
		return customerStore.GetSegmentSummary()
	}
	return nil, nil
}
