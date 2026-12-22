/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    hello.go
 * @Brief     :    HelloAgent - simple validation agent that returns "Hello from {name}!".
 *                  Used for Week 1 validation to ensure the Agent framework is working.
 * @History   :
 *    2026-10-10 Initial: simple test agent for framework validation
 *------------------------------------------------------------------------------
 */

package common

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/rivision/rivision_hub/hub_app/internal/agent"
)

// HelloAgent is a simple validation agent for testing the Agent framework.
type HelloAgent struct{}

// NewHelloAgent creates a new HelloAgent.
func NewHelloAgent() *HelloAgent {
	return &HelloAgent{}
}

// Name returns the agent identifier.
func (a *HelloAgent) Name() string {
	return "hello"
}

// Description describes what the agent does.
func (a *HelloAgent) Description() string {
	return "A simple greeting agent. Returns 'Hello from {name}!' with the provided name. Use this for testing the agent framework."
}

// Parameters returns the JSON Schema for agent parameters.
func (a *HelloAgent) Parameters() json.RawMessage {
	return json.RawMessage(`{
		"type": "object",
		"properties": {
			"name": {
				"type": "string",
				"description": "The name to greet"
			}
		},
		"required": ["name"]
	}`)
}

// Run executes the HelloAgent.
func (a *HelloAgent) Run(ctx context.Context, args map[string]any, session *agent.Session) (<-chan *agent.AgentEvent, error) {
	ch := make(chan *agent.AgentEvent, 10)

	go func() {
		defer close(ch)

		// Emit agent start event
		select {
		case ch <- agent.NewAgentStart(a.Name(), args):
		case <-ctx.Done():
			return
		}

		// Get name from args
		name, ok := args["name"].(string)
		if !ok || name == "" {
			name = "World"
		}

		// Emit text delta with greeting
		greeting := fmt.Sprintf("Hello from %s!", name)
		select {
		case ch <- agent.NewTextDelta(a.Name(), greeting):
		case <-ctx.Done():
			return
		}

		// Emit agent end event
		select {
		case ch <- agent.NewAgentEnd(a.Name()):
		case <-ctx.Done():
			return
		}
	}()

	return ch, nil
}

// Ensure HelloAgent implements agent.Agent
var _ agent.Agent = (*HelloAgent)(nil)
