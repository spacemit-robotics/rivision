/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    matches.go
 * @Brief     :    Retail product-customer matching engine.
 *                  Part of Week 9-10 ToB Retail scenario (spec.md §17.2).
 * @History   :
 *    2026-10-10 Initial: Week 9 Retail Knowledge Base
 *------------------------------------------------------------------------------
 */

package retail

import (
	"fmt"
	"sort"
	"strings"
)

// =============================================================================
// Match Rule Types
// =============================================================================

// MatchRule defines a product-customer matching rule.
type MatchRule struct {
	ID          string         `json:"id"`
	Name        string         `json:"name"`
	Condition   MatchCondition `json:"condition"`
	TargetProduct string       `json:"target_product"` // Product ID or category
	Weight      float64        `json:"weight"`        // Rule weight (0-1)
	Description string         `json:"description"`
	Enabled     bool           `json:"enabled"`
	CreatedAt  int64          `json:"created_at"`
}

// MatchCondition defines when a rule should apply.
type MatchCondition struct {
	CustomerSegment []CustomerSegment `json:"customer_segment,omitempty"` // Match segments
	CustomerTags   []string          `json:"customer_tags,omitempty"`    // Match customer tags
	CustomerAgeMin int               `json:"age_min,omitempty"`          // Min age
	CustomerAgeMax int               `json:"age_max,omitempty"`          // Max age
	CustomerGender string             `json:"gender,omitempty"`            // Match gender
	Preferences   []string          `json:"preferences,omitempty"`     // Match preferences
	MinSpent      float64           `json:"min_spent,omitempty"`        // Min total spent
	MaxSpent      float64           `json:"max_spent,omitempty"`        // Max total spent
	// Time-based conditions
	TimeOfDay     []int            `json:"time_of_day,omitempty"`     // 0=凌晨, 6=早上, 12=中午, 18=下午, 21=晚上
	DayOfWeek     []int            `json:"day_of_week,omitempty"`     // 1-7
}

// MatchScore represents a product match with score.
type MatchScore struct {
	Product   *Product `json:"product"`
	Score     float64  `json:"score"`
	Reasons   []string `json:"reasons"`    // Why this product was recommended
	RuleID    string   `json:"rule_id"`    // Matching rule ID
	MatchType string   `json:"match_type"` // "rule" / "similar" / "llm"
}

// =============================================================================
// Product Match Engine
// =============================================================================

// MatchEngine provides product-customer matching capabilities.
type MatchEngine struct {
	productStore ProductStore
	customerStore CustomerStore
	rules     []MatchRule
	llmClient interface {
		ChatCompletion(prompt string) (string, error)
	}
}

// NewMatchEngine creates a new match engine.
func NewMatchEngine(productStore ProductStore, customerStore CustomerStore) *MatchEngine {
	return &MatchEngine{
		productStore:  productStore,
		customerStore: customerStore,
		rules:         make([]MatchRule, 0),
	}
}

// SetLLMClient sets the LLM client for enhanced matching.
func (e *MatchEngine) SetLLMClient(client interface {
	ChatCompletion(prompt string) (string, error)
}) {
	e.llmClient = client
}

// AddRule adds a matching rule.
func (e *MatchEngine) AddRule(rule MatchRule) {
	e.rules = append(e.rules, rule)
}

// MatchForCustomer finds products matching a customer profile.
func (e *MatchEngine) MatchForCustomer(customer *Customer, limit int) ([]MatchScore, error) {
	if limit <= 0 {
		limit = 10
	}

	var scores []MatchScore

	// 1. Rule-based matching
	ruleScores := e.matchByRules(customer)
	scores = append(scores, ruleScores...)

	// 2. Category-based matching (customer preferences)
	categoryScores := e.matchByPreferences(customer)
	scores = append(scores, categoryScores...)

	// 3. Similar customer matching
	similarScores, _ := e.matchSimilarCustomers(customer, limit)
	scores = append(scores, similarScores...)

	// Deduplicate and sort by score
	uniqueScores := e.deduplicateAndSort(scores)

	// Apply limit
	if len(uniqueScores) > limit {
		uniqueScores = uniqueScores[:limit]
	}

	return uniqueScores, nil
}

// matchByRules matches products using defined rules.
func (e *MatchEngine) matchByRules(customer *Customer) []MatchScore {
	var scores []MatchScore

	for _, rule := range e.rules {
		if !rule.Enabled {
			continue
		}

		if e.conditionMatches(&rule.Condition, customer) {
			// Get target products
			var products []*Product
			if isCategory(rule.TargetProduct) {
				products, _ = e.productStore.GetByCategory(rule.TargetProduct, 20)
			} else {
				if p, _ := e.productStore.Get(rule.TargetProduct); p != nil {
					products = append(products, p)
				}
			}

			for _, p := range products {
				scores = append(scores, MatchScore{
					Product:   p,
					Score:     rule.Weight,
					Reasons:   []string{rule.Description},
					RuleID:    rule.ID,
					MatchType: "rule",
				})
			}
		}
	}

	return scores
}

// matchByPreferences matches products based on customer preferences.
func (e *MatchEngine) matchByPreferences(customer *Customer) []MatchScore {
	var scores []MatchScore

	for _, pref := range customer.Preferences {
		// Try to find products by category/tag matching preference
		var products []*Product

		// Try as category
		if products, _ = e.productStore.GetByCategory(pref, 10); len(products) == 0 {
			// Try as tag
			products, _ = e.productStore.GetByTag(pref, 10)
		}

		for _, p := range products {
			// Check if already matched
			duplicate := false
			for _, s := range scores {
				if s.Product.ID == p.ID {
					duplicate = true
					break
				}
			}
			if duplicate {
				continue
			}

			scores = append(scores, MatchScore{
				Product:   p,
				Score:     0.7, // Preference match
				Reasons:   []string{fmt.Sprintf("匹配您的%s偏好", pref)},
				MatchType: "preference",
			})
		}
	}

	return scores
}

// matchSimilarCustomers finds products bought by similar customers.
func (e *MatchEngine) matchSimilarCustomers(customer *Customer, limit int) ([]MatchScore, error) {
	var scores []MatchScore

	// Find customers with similar segment or preferences
	segmentCustomers, err := e.customerStore.GetBySegment(customer.Segment, 20)
	if err != nil {
		return scores, err
	}

	// Collect products purchased by similar customers
	productScores := make(map[string]float64)
	productReasons := make(map[string][]string)

	for _, c := range segmentCustomers {
		if c.ID == customer.ID {
			continue
		}

		// Weight by how similar the customer is
		similarity := e.calculateSimilarity(customer, c)
		if similarity < 0.3 {
			continue
		}

		for _, record := range c.PurchaseHistory {
			productScores[record.ProductID] += similarity
			if len(productReasons[record.ProductID]) == 0 {
				productReasons[record.ProductID] = append(productReasons[record.ProductID],
					fmt.Sprintf("%d位相似客户购买", len(c.PurchaseHistory)))
			}
		}
	}

	// Convert to MatchScore
	for productID, score := range productScores {
		// Skip if customer already purchased
		alreadyBought := false
		for _, record := range customer.PurchaseHistory {
			if record.ProductID == productID {
				alreadyBought = true
				break
			}
		}
		if alreadyBought {
			continue
		}

		// Normalize score
		normalizedScore := score / float64(len(segmentCustomers))
		if normalizedScore > 1 {
			normalizedScore = 1
		}

		if p, _ := e.productStore.Get(productID); p != nil {
			scores = append(scores, MatchScore{
				Product:   p,
				Score:     normalizedScore,
				Reasons:   productReasons[productID],
				MatchType: "similar",
			})
		}
	}

	return scores, nil
}

// calculateSimilarity calculates similarity between two customers (0-1).
func (e *MatchEngine) calculateSimilarity(a, b *Customer) float64 {
	if a.Segment == b.Segment {
		return 0.4
	}

	// Count shared preferences
	sharedPrefs := 0
	for _, prefA := range a.Preferences {
		for _, prefB := range b.Preferences {
			if prefA == prefB {
				sharedPrefs++
			}
		}
	}

	if len(a.Preferences) == 0 || len(b.Preferences) == 0 {
		return 0.1
	}

	prefScore := float64(sharedPrefs) / float64(len(a.Preferences)+len(b.Preferences))*2
	return prefScore
}

// conditionMatches checks if a condition matches a customer.
func (e *MatchEngine) conditionMatches(cond *MatchCondition, customer *Customer) bool {
	// Check segment
	if len(cond.CustomerSegment) > 0 {
		found := false
		for _, seg := range cond.CustomerSegment {
			if customer.Segment == seg {
				found = true
				break
			}
		}
		if !found {
			return false
		}
	}

	// Check tags
	if len(cond.CustomerTags) > 0 {
		found := false
		for _, tag := range cond.CustomerTags {
			for _, ct := range customer.Tags {
				if strings.Contains(ct, tag) {
					found = true
					break
				}
			}
			if found {
				break
			}
		}
		if !found {
			return false
		}
	}

	// Check age
	if cond.CustomerAgeMin > 0 && customer.Age < cond.CustomerAgeMin {
		return false
	}
	if cond.CustomerAgeMax > 0 && customer.Age > cond.CustomerAgeMax {
		return false
	}

	// Check gender
	if cond.CustomerGender != "" && customer.Gender != cond.CustomerGender {
		return false
	}

	// Check preferences
	if len(cond.Preferences) > 0 {
		found := false
		for _, pref := range cond.Preferences {
			for _, cp := range customer.Preferences {
				if strings.Contains(cp, pref) {
					found = true
					break
				}
			}
			if found {
				break
			}
		}
		if !found {
			return false
		}
	}

	// Check spending range
	if cond.MinSpent > 0 && customer.TotalSpent < cond.MinSpent {
		return false
	}
	if cond.MaxSpent > 0 && customer.TotalSpent > cond.MaxSpent {
		return false
	}

	return true
}

// deduplicateAndSort removes duplicates and sorts by score descending.
func (e *MatchEngine) deduplicateAndSort(scores []MatchScore) []MatchScore {
	seen := make(map[string]*MatchScore)

	for i := range scores {
		existing := seen[scores[i].Product.ID]
		if existing == nil || scores[i].Score > existing.Score {
			seen[scores[i].Product.ID] = &scores[i]
		} else if scores[i].Score == existing.Score {
			// Merge reasons
			existing.Reasons = append(existing.Reasons, scores[i].Reasons...)
		}
	}

	result := make([]MatchScore, 0, len(seen))
	for _, s := range seen {
		result = append(result, *s)
	}

	sort.Slice(result, func(i, j int) bool {
		return result[i].Score > result[j].Score
	})

	return result
}

// FindSimilarProducts finds products similar to a given product.
func (e *MatchEngine) FindSimilarProducts(productID string, limit int) ([]*Product, error) {
	if limit <= 0 {
		limit = 10
	}

	product, err := e.productStore.Get(productID)
	if err != nil || product == nil {
		return nil, fmt.Errorf("product not found")
	}

	var similar []*Product

	// Find by same category
	if categoryProducts, err := e.productStore.GetByCategory(product.Category, limit+1); err == nil {
		for _, p := range categoryProducts {
			if p.ID != product.ID {
				similar = append(similar, p)
			}
		}
	}

	// Find by shared tags
	for _, tag := range product.Tags {
		if tagProducts, err := e.productStore.GetByTag(tag, 5); err == nil {
			for _, p := range tagProducts {
				if p.ID != product.ID && !containsProduct(similar, p.ID) {
					similar = append(similar, p)
				}
			}
		}
	}

	// Apply limit
	if len(similar) > limit {
		similar = similar[:limit]
	}

	return similar, nil
}

// FindComplementaryProducts finds products that complement a given product.
func (e *MatchEngine) FindComplementaryProducts(productID string) ([]*Product, error) {
	product, err := e.productStore.Get(productID)
	if err != nil || product == nil {
		return nil, fmt.Errorf("product not found")
	}

	// Define complementary categories
	complementMap := map[string][]string{
		"手机":   {"配件", "耳机", "保护壳"},
		"电脑":   {"配件", "鼠标", "键盘"},
		"配件":   {"手机", "电脑"},
		"电器":   {"配件"},
	}

	complementary, _ := complementMap[product.Category]
	var products []*Product

	for _, cat := range complementary {
		if catProducts, err := e.productStore.GetByCategory(cat, 5); err == nil {
			for _, p := range catProducts {
				products = append(products, p)
			}
		}
	}

	return products, nil
}

// =============================================================================
// LLM-Enhanced Matching
// =============================================================================

// EnhanceWithLLM uses LLM to provide additional matching insights.
func (e *MatchEngine) EnhanceWithLLM(customer *Customer, products []*Product) ([]string, error) {
	if e.llmClient == nil {
		return nil, nil
	}

	// Build prompt for LLM
	var prefStrings []string
	for _, p := range customer.Preferences {
		prefStrings = append(prefStrings, p)
	}

	var productStrings []string
	for _, p := range products {
		productStrings = append(productStrings, fmt.Sprintf("%s(%s, ¥%.2f)", p.Name, p.Category, p.Price))
	}

	prompt := fmt.Sprintf(`
客户信息:
- 姓名: %s
- 性别: %s
- 年龄: %d
- 消费等级: %s
- 偏好: %s
- 累计消费: ¥%.2f

推荐产品:
%s

请给出2-3条个性化的产品推荐理由。
`, customer.Name, customer.Gender, customer.Age, customer.Segment,
		strings.Join(prefStrings, ","), customer.TotalSpent,
		strings.Join(productStrings, "\n"))

	insights, err := e.llmClient.ChatCompletion(prompt)
	if err != nil {
		return nil, err
	}

	// Split into individual insights
	lines := strings.Split(insights, "\n")
	var result []string
	for _, line := range lines {
		line = strings.TrimSpace(line)
		if line != "" && len(line) > 10 {
			result = append(result, line)
		}
	}

	return result, nil
}

// =============================================================================
// Helper Functions
// =============================================================================

// isCategory checks if a string represents a category (vs product ID).
func isCategory(s string) bool {
	// Categories are typically Chinese or short English words
	return len(s) <= 10 && (isChinese(s) || strings.ToLower(s) == s)
}

// isChinese checks if string contains Chinese characters.
func isChinese(s string) bool {
	for _, r := range s {
		if r >= 0x4e00 && r <= 0x9fa5 {
			return true
		}
	}
	return false
}

// containsProduct checks if a product ID exists in a slice.
func containsProduct(products []*Product, id string) bool {
	for _, p := range products {
		if p.ID == id {
			return true
		}
	}
	return false
}

// =============================================================================
// Default Rules
// =============================================================================

// InitDefaultRules initializes default matching rules.
func (e *MatchEngine) InitDefaultRules() {
	e.rules = []MatchRule{
		{
			ID:          "rule-vip-electronics",
			Name:        "VIP客户推荐电子产品",
			Condition:   MatchCondition{CustomerSegment: []CustomerSegment{SegmentVIP}},
			TargetProduct: "手机",
			Weight:      0.9,
			Description: "VIP客户推荐高端手机",
			Enabled:     true,
		},
		{
			ID:          "rule-new-discount",
			Name:        "新客户折扣推荐",
			Condition:   MatchCondition{CustomerSegment: []CustomerSegment{SegmentNew}},
			TargetProduct: "配件",
			Weight:      0.8,
			Description: "新客户推荐入门级配件",
			Enabled:     true,
		},
		{
			ID:          "rule-regular-upgrade",
			Name:        "普通客户升级推荐",
			Condition:   MatchCondition{CustomerSegment: []CustomerSegment{SegmentRegular}},
			TargetProduct: "电脑",
			Weight:      0.7,
			Description: "普通客户推荐电脑升级",
			Enabled:     true,
		},
	}
}
