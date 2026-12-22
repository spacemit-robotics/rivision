// Package api implements Hub HTTP API handlers.
//
// ★ Layer 2 方案 C (2026-10-10):
//   rule_cel.go 提供 CEL DSL 编译/评估辅助函数,
//   与 worker/internal/rule/syncer.go 中的 BuildCELFromHubRule 等价.
//   用于 Hub 端 DSL 测试 API (POST /api/v1/rules/dsl-test).
package api

import (
	"fmt"
	"strconv"
	"strings"

	"cel.dev/cel-go/cel"
	"cel.dev/cel-go/common/types"
	"cel.dev/cel-go/common/types/ref"
	"github.com/rivision/rivision_hub/hub_app/internal/storage"
)

// buildCELFromStages 把 Hub RuleStage[] 转为 CEL 表达式字符串.
// 与 worker/internal/rule/syncer.go BuildCELFromHubRule 等价.
func buildCELFromStages(stages []storage.RuleStage) string {
	var parts []string
	for _, stage := range stages {
		for _, cond := range stage.Conditions {
			expr := conditionToCEL(cond)
			if expr == "" {
				continue
			}
			parts = append(parts, expr)
		}
	}
	if len(parts) == 0 {
		return ""
	}
	return strings.Join(parts, " && ")
}

// conditionToCEL 单个条件转 CEL 表达式片段.
// 与 worker/internal/rule/syncer.go ConditionToCEL 等价.
func conditionToCEL(cond storage.RuleCondition) string {
	field := cond.Field
	op := cond.Operator
	val := cond.Value

	switch field {
	case "class_name", "class_zh_name":
		v := formatValue(val)
		switch op {
		case "==":
			return field + " == " + v
		case "!=":
			return field + " != " + v
		case "in":
			return field + " in " + v
		case "not_in":
			return "!(" + field + " in " + v + ")"
		case "contains":
			return field + ".contains(" + v + ")"
		}
	case "confidence":
		v := formatValue(val)
		switch op {
		case ">":
			return "confidence > " + v
		case ">=":
			return "confidence >= " + v
		case "<":
			return "confidence < " + v
		case "<=":
			return "confidence <= " + v
		case "==":
			return "confidence == " + v
		}
	case "description", "vlm_description":
		v := formatValue(val)
		switch op {
		case "contains":
			return "description.contains(" + v + ")"
		case "not_contains":
			return "!description.contains(" + v + ")"
		case "starts_with":
			return "description.startsWith(" + v + ")"
		}
	case "camera_id", "stream_id":
		v := formatValue(val)
		switch op {
		case "==":
			return field + " == " + v
		case "in":
			return field + " in " + v
		case "contains":
			return field + ".contains(" + v + ")"
		}
	case "hour":
		v := formatValue(val)
		switch op {
		case ">", ">=", "<", "<=", "==", "in":
			return "hour " + op + " " + v
		}
	case "count":
		v := formatValue(val)
		switch op {
		case ">", ">=", "<", "<=", "==":
			return "count " + op + " " + v
		}
	}
	return "false"
}

// formatValue 把 interface{} 转为 CEL 字符串字面量.
func formatValue(v interface{}) string {
	switch val := v.(type) {
	case string:
		return strconv.Quote(val)
	case float64:
		if val == float64(int64(val)) {
			return strconv.FormatInt(int64(val), 10)
		}
		return strconv.FormatFloat(val, 'f', -1, 64)
	case int:
		return strconv.Itoa(val)
	case int64:
		return strconv.FormatInt(val, 10)
	case bool:
		return strconv.FormatBool(val)
	case []interface{}:
		parts := make([]string, len(val))
		for i, item := range val {
			parts[i] = formatValue(item)
		}
		return "[" + strings.Join(parts, ", ") + "]"
	default:
		return "null"
	}
}

// compileAndEvalCEL 编译并评估 CEL 表达式.
func compileAndEvalCEL(celExpr string, ctx map[string]interface{}) (*bool, error) {
	if celExpr == "" {
		b := false
		return &b, nil
	}

	env, err := cel.NewEnv(
		cel.Variable("class_name", cel.StringType),
		cel.Variable("class_zh_name", cel.StringType),
		cel.Variable("confidence", cel.DoubleType),
		cel.Variable("camera_id", cel.StringType),
		cel.Variable("description", cel.StringType),
		cel.Variable("hour", cel.IntType),
		cel.Variable("count", cel.IntType),
		cel.Function("contains",
			cel.Overload("contains_string_string",
				[]*cel.Type{cel.StringType, cel.StringType},
				cel.BoolType,
				cel.BinaryBinding(func(lhs, rhs ref.Val) ref.Val {
					return types.Bool(strings.Contains(string(lhs.(types.String)), string(rhs.(types.String))))
				}),
			),
		),
		cel.Function("startsWith",
			cel.Overload("startsWith_string_string",
				[]*cel.Type{cel.StringType, cel.StringType},
				cel.BoolType,
				cel.BinaryBinding(func(lhs, rhs ref.Val) ref.Val {
					return types.Bool(strings.HasPrefix(string(lhs.(types.String)), string(rhs.(types.String))))
				}),
			),
		),
	)
	if err != nil {
		return nil, fmt.Errorf("build CEL env: %w", err)
	}

	ast, issues := env.Compile(celExpr)
	if issues != nil && issues.Err() != nil {
		return nil, fmt.Errorf("compile: %w", issues.Err())
	}

	prog, err := env.Program(ast)
	if err != nil {
		return nil, fmt.Errorf("build program: %w", err)
	}

	// 构造输入
	args := map[string]interface{}{}
	if ctx != nil {
		for k, v := range ctx {
			switch k {
			case "confidence":
				if f, ok := v.(float64); ok {
					args[k] = f
				}
			case "class_name", "class_zh_name", "camera_id", "description":
				if s, ok := v.(string); ok {
					args[k] = s
				}
			case "hour", "count":
				if i, ok := v.(float64); ok {
					args[k] = int(i)
				} else if i2, ok := v.(int); ok {
					args[k] = i2
				}
			}
		}
	}

	out, _, err := prog.Eval(args)
	if err != nil {
		return nil, fmt.Errorf("eval: %w", err)
	}
	b, ok := out.Value().(bool)
	if !ok {
		return nil, nil
	}
	return &b, nil
}
