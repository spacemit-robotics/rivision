/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    retriever.go
 * @Brief     :    Retriever implementations for RAG system.
 * @History   :
 *    2026-10-10 Initial: Phase 2 Week 14 RAG System
 *------------------------------------------------------------------------------
 */

package rag

import (
	"context"
	"math"
	"sort"
	"strings"
)

// Retriever retrieves relevant chunks for a query.
type Retriever interface {
	// Retrieve returns relevant chunks for a query.
	Retrieve(ctx context.Context, query string, topK int) ([]Chunk, error)
}

// Chunk represents a retrievable content chunk.
type Chunk struct {
	ID       string
	Content  string
	Metadata map[string]any
	Score    float64
}

// VectorRetriever retrieves chunks based on embedding similarity.
type VectorRetriever struct {
	chunks   []Chunk
	embedder Embedder
	index    map[string]Vector
	topK     int
}

// NewVectorRetriever creates a new vector retriever.
func NewVectorRetriever(chunks []Chunk, embedder Embedder, topK int) *VectorRetriever {
	return &VectorRetriever{
		chunks:   chunks,
		embedder: embedder,
		index:    make(map[string]Vector),
		topK:     topK,
	}
}

// Index builds the vector index for chunks.
func (r *VectorRetriever) Index(ctx context.Context) error {
	texts := make([]string, len(r.chunks))
	for i, c := range r.chunks {
		texts[i] = c.Content
	}

	vectors, err := r.embedder.EmbedText(ctx, texts)
	if err != nil {
		return err
	}

	for i, c := range r.chunks {
		r.index[c.ID] = vectors[i]
	}
	return nil
}

// Retrieve returns top-K similar chunks.
func (r *VectorRetriever) Retrieve(ctx context.Context, query string, topK int) ([]Chunk, error) {
	if topK <= 0 {
		topK = r.topK
		if topK <= 0 {
			topK = 5
		}
	}

	queryVec, err := r.embedder.EmbedQuery(ctx, query)
	if err != nil {
		return nil, err
	}

	// Calculate similarities
	type scoredChunk struct {
		chunk Chunk
		score float64
	}
	var scored []scoredChunk

	for _, c := range r.chunks {
		vec, ok := r.index[c.ID]
		if !ok {
			continue
		}
		score := cosineSimilarity(queryVec, vec)
		scored = append(scored, scoredChunk{chunk: c, score: score})
	}

	// Sort by score descending
	sort.Slice(scored, func(i, j int) bool {
		return scored[i].score > scored[j].score
	})

	// Return top-K
	result := make([]Chunk, 0, topK)
	for i := 0; i < topK && i < len(scored); i++ {
		c := scored[i].chunk
		c.Score = scored[i].score
		result = append(result, c)
	}

	return result, nil
}

// cosineSimilarity computes cosine similarity between two vectors.
func cosineSimilarity(a, b Vector) float64 {
	if len(a) != len(b) {
		return 0
	}

	var dotProduct, normA, normB float64
	for i := range a {
		dotProduct += float64(a[i] * b[i])
		normA += float64(a[i] * a[i])
		normB += float64(b[i] * b[i])
	}

	if normA == 0 || normB == 0 {
		return 0
	}

	return dotProduct / (math.Sqrt(normA) * math.Sqrt(normB))
}

// SimpleRetriever retrieves chunks based on keyword matching.
type SimpleRetriever struct {
	chunks []Chunk
	topK   int
}

// NewSimpleRetriever creates a new simple retriever.
func NewSimpleRetriever(chunks []Chunk, topK int) *SimpleRetriever {
	return &SimpleRetriever{
		chunks: chunks,
		topK:   topK,
	}
}

// Retrieve returns relevant chunks based on keyword matching.
func (r *SimpleRetriever) Retrieve(ctx context.Context, query string, topK int) ([]Chunk, error) {
	if topK <= 0 {
		topK = r.topK
		if topK <= 0 {
			topK = 5
		}
	}

	queryWords := strings.Fields(strings.ToLower(query))

	type scoredChunk struct {
		chunk Chunk
		score float64
	}
	var scored []scoredChunk

	for _, c := range r.chunks {
		content := strings.ToLower(c.Content)
		score := 0.0
		for _, word := range queryWords {
			if strings.Contains(content, word) {
				score++
			}
		}
		if score > 0 {
			scored = append(scored, scoredChunk{chunk: c, score: score})
		}
	}

	// Sort by score descending
	sort.Slice(scored, func(i, j int) bool {
		return scored[i].score > scored[j].score
	})

	// Return top-K
	result := make([]Chunk, 0, topK)
	for i := 0; i < topK && i < len(scored); i++ {
		c := scored[i].chunk
		c.Score = scored[i].score
		result = append(result, c)
	}

	return result, nil
}

// HybridRetriever combines keyword and vector retrieval.
type HybridRetriever struct {
	vectorRetriever *VectorRetriever
	simpleRetriever *SimpleRetriever
	topK            int
	vectorWeight    float64
	keywordWeight   float64
}

// NewHybridRetriever creates a new hybrid retriever.
func NewHybridRetriever(chunks []Chunk, embedder Embedder, topK int) *HybridRetriever {
	return &HybridRetriever{
		vectorRetriever: NewVectorRetriever(chunks, embedder, topK),
		simpleRetriever: NewSimpleRetriever(chunks, topK),
		topK:            topK,
		vectorWeight:    0.7,
		keywordWeight:   0.3,
	}
}

// Index builds indexes for both retrievers.
func (r *HybridRetriever) Index(ctx context.Context) error {
	return r.vectorRetriever.Index(ctx)
}

// Retrieve returns combined results from both retrievers.
func (r *HybridRetriever) Retrieve(ctx context.Context, query string, topK int) ([]Chunk, error) {
	if topK <= 0 {
		topK = r.topK
		if topK <= 0 {
			topK = 5
		}
	}

	vectorChunks, err := r.vectorRetriever.Retrieve(ctx, query, topK*2)
	if err != nil {
		return nil, err
	}

	keywordChunks, err := r.simpleRetriever.Retrieve(ctx, query, topK*2)
	if err != nil {
		return nil, err
	}

	// Combine scores
	scoreMap := make(map[string]float64)
	chunkMap := make(map[string]Chunk)

	for _, c := range vectorChunks {
		scoreMap[c.ID] = r.vectorWeight * c.Score
		chunkMap[c.ID] = c
	}

	for _, c := range keywordChunks {
		scoreMap[c.ID] += r.keywordWeight * c.Score
		chunkMap[c.ID] = c
	}

	// Sort by combined score
	type scored struct {
		id    string
		chunk Chunk
		score float64
	}
	var scoredList []scored
	for id, score := range scoreMap {
		c := chunkMap[id]
		c.Score = score
		scoredList = append(scoredList, scored{id: id, chunk: c, score: score})
	}

	sort.Slice(scoredList, func(i, j int) bool {
		return scoredList[i].score > scoredList[j].score
	})

	result := make([]Chunk, 0, topK)
	for i := 0; i < topK && i < len(scoredList); i++ {
		result = append(result, scoredList[i].chunk)
	}

	return result, nil
}

// BM25Scorer implements BM25 scoring for keyword retrieval.
type BM25Scorer struct {
	k1 float64
	b  float64
	avgDL float64
	docFreq map[string]int
	docLens []int
}

// NewBM25Scorer creates a new BM25 scorer.
func NewBM25Scorer() *BM25Scorer {
	return &BM25Scorer{
		k1: 1.5,
		b:  0.75,
		docFreq: make(map[string]int),
	}
}

// Index indexes documents for BM25 scoring.
func (s *BM25Scorer) Index(chunks []Chunk) {
	s.docLens = make([]int, len(chunks))
	totalLen := 0

	for i, c := range chunks {
		words := strings.Fields(strings.ToLower(c.Content))
		s.docLens[i] = len(words)
		totalLen += len(words)

		wordSet := make(map[string]bool)
		for _, word := range words {
			if !wordSet[word] {
				s.docFreq[word]++
				wordSet[word] = true
			}
		}
	}

	if len(chunks) > 0 {
		s.avgDL = float64(totalLen) / float64(len(chunks))
	}
}

// Score calculates BM25 score for a query against a document.
func (s *BM25Scorer) Score(query string, docIndex int) float64 {
	if docIndex < 0 || docIndex >= len(s.docLens) {
		return 0
	}

	docLen := s.docLens[docIndex]
	queryWords := strings.Fields(strings.ToLower(query))
	N := len(s.docLens)

	var score float64
	for _, word := range queryWords {
		df, ok := s.docFreq[word]
		if !ok {
			continue
		}

		// Simplified BM25 term frequency component
		tf := float64(strings.Count(strings.ToLower(query), word))
		idf := math.Log(float64(N) / float64(df+1))

		numerator := tf * (s.k1 + 1)
		denominator := tf + s.k1*(1-s.b+s.b*float64(docLen)/s.avgDL)

		score += idf * (numerator / denominator)
	}

	return score
}
