/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    cel.go
 * @Brief     :    编排层的 CEL 条件求值 (与既有 rule_cel.go 同族但作用域不同).
 * @History   :
 *    2026-10-28 Initial: Phase 2
 *------------------------------------------------------------------------------
 */

package orchestration

import (
	"context"
	"fmt"
	"strings"

	"cel.dev/cel-go/cel"
	"cel.dev/cel-go/common/types"
	"cel.dev/cel-go/common/types/ref"
)

// CEL 环境变量名 (编排层作用域).
//
// ★ 与 rule_cel.go 的区别 (必须分清, 否则两条链路的条件语义会串):
//
//	rule_cel.go  → 告警规则求值: class_name / class_zh_name / confidence /
//	               camera_id / description / hour / count
//	cel.go (本文件) → 编排层求值: inputs / outputs / task_id
//	                 + 每个已完成 step 的输出 (扁平化到顶层)
//
//	编排层需要访问"上游步骤的输出", 而规则层没有这个概念.
//	若共用一个 env, 变量名会冲突且语义混乱 ⇒ 各自独立编译.
const (
	celVarInputs  = "inputs"
	celVarOutputs = "outputs"
	celVarTaskID  = "task_id"
)

// celEnv 是编排层的 CEL 环境 (编译期声明).
//
// 声明为 map 类型 (cel.MapType) —— 因为 inputs/outputs 的结构随 Recipe 变化,
// 无法静态声明字段.
//
// 构造失败 (CEL 类型系统不接受这些声明) ⇒ 环境为 nil, 求值时降级为
// "条件不生效" (即命中), 而不是让整个引擎起不来.
var celEnv = mustCELEnv()

func mustCELEnv() *cel.Env {
	env, err := cel.NewEnv(
		cel.Variable(celVarInputs, cel.MapType(cel.StringType, cel.DynType)),
		cel.Variable(celVarOutputs, cel.MapType(cel.StringType, cel.DynType)),
		cel.Variable(celVarTaskID, cel.StringType),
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
		// 不 panic: 编排层不应因 CEL 环境构造失败而无法启动.
		return nil
	}
	return env
}

// CELCondition 是 ConditionEvaluator 的 CEL 实现.
//
// 编译失败 ⇒ 返回 error (调用方保守跳过该步).
// 求值失败 ⇒ 返回 error.
// 空表达式 ⇒ 命中 (true).
func CELCondition(ctx context.Context, expr string, env map[string]any) (bool, error) {
	if strings.TrimSpace(expr) == "" {
		return true, nil
	}
	if celEnv == nil {
		return true, fmt.Errorf("cel environment unavailable; condition %q treated as hit", expr)
	}
	ast, issues := celEnv.Compile(expr)
	if issues != nil && issues.Err() != nil {
		return false, fmt.Errorf("cel compile %q: %w", expr, issues.Err())
	}
	prog, err := celEnv.Program(ast)
	if err != nil {
		return false, fmt.Errorf("cel program %q: %w", expr, err)
	}
	// 构造求值输入: 只传已声明的变量.
	args := map[string]any{}
	if v, ok := env[celVarInputs]; ok {
		args[celVarInputs] = v
	}
	if v, ok := env[celVarOutputs]; ok {
		args[celVarOutputs] = v
	}
	if v, ok := env[celVarTaskID]; ok {
		if s, ok := v.(string); ok {
			args[celVarTaskID] = s
		}
	}
	out, _, err := prog.Eval(args)
	if err != nil {
		return false, fmt.Errorf("cel eval %q: %w", expr, err)
	}
	b, ok := out.Value().(bool)
	if !ok {
		return false, fmt.Errorf("cel eval %q: result is not bool (%T)", expr, out.Value())
	}
	return b, nil
}
