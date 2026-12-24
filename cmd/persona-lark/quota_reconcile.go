// Author: xiaolicheng
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"sort"
	"time"

	"github.com/xiao1icheng/persona-lark/internal/models"
	"github.com/xiao1icheng/persona-lark/internal/persona"
)

func runQuotaReconcile(args []string) {
	fs := flag.NewFlagSet("quota-reconcile", flag.ExitOnError)
	home := fs.String("home", "", "Studio 数据目录")
	doRun := fs.Bool("run", false, "立即执行一次 Persona 号池配额巡检与自动摘除/恢复")
	statusOnly := fs.Bool("status", false, "仅查看当前挂起待自动恢复清单与各号池配额状态")
	asJSON := fs.Bool("json", false, "以 JSON 格式输出结果")
	_ = fs.Parse(args)

	cfg, _, st := loadCore(*home)
	if !*doRun && !*statusOnly {
		*statusOnly = true
	}

	if *doRun {
		pc, err := persona.NewFromConfig(cfg)
		if err != nil {
			fatalf("连接 Persona Hub 失败：%v", err)
		}
		userHome, _ := os.UserHomeDir()
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		res := models.RunPersonaLauncherReconciler(ctx, cfg, st, pc, userHome, nil, time.Now().UTC())
		if *asJSON {
			enc := json.NewEncoder(os.Stdout)
			enc.SetIndent("", "  ")
			_ = enc.Encode(res)
			return
		}
		fmt.Printf("巡检完成（evaluated=%v refreshed=%v）：摘除 %d 项，恢复 %d 项，错误 %d 项\n",
			res.Evaluated, res.RefreshedUsage, len(res.SuspendedChanges), len(res.RestoredChanges), len(res.Errors))
		for _, c := range res.RestoredChanges {
			fmt.Printf("  [恢复] @%s <- %s（%s）\n", c.RoleID, c.Launcher, c.Reason)
		}
		for _, c := range res.SuspendedChanges {
			fmt.Printf("  [摘除] @%s -/-> %s（%s，重置：%s）\n", c.RoleID, c.Launcher, c.Reason, c.ResetsAt)
		}
		for _, e := range res.Errors {
			fmt.Printf("  [错误] %s\n", e)
		}
		printReconcilerStateSummary(res.State)
		return
	}

	state := models.LoadReconcilerState(st)
	if *asJSON {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		_ = enc.Encode(state)
		return
	}
	printReconcilerStateSummary(state)
}

func printReconcilerStateSummary(state models.ReconcilerState) {
	if state.LastCheckedAt != nil {
		fmt.Printf("最近巡检：%s\n", state.LastCheckedAt.Local().Format("2006-01-02 15:04:05"))
	} else {
		fmt.Println("最近巡检：尚未执行")
	}
	if len(state.LauncherSummary) > 0 {
		keys := make([]string, 0, len(state.LauncherSummary))
		for k := range state.LauncherSummary {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		fmt.Println("各号池配额状态：")
		for _, k := range keys {
			fmt.Printf("  - %-14s %s\n", k, state.LauncherSummary[k])
		}
	}
	if len(state.Suspended) == 0 && len(state.SuspendedPurposes) == 0 {
		fmt.Println("挂起待自动恢复：无")
		return
	}
	if len(state.Suspended) > 0 {
		keys := make([]string, 0, len(state.Suspended))
		for k := range state.Suspended {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		fmt.Printf("角色候选挂起待自动恢复（共 %d 项，额度重置后按默认基线自动恢复）：\n", len(keys))
		for _, k := range keys {
			sc := state.Suspended[k]
			primaryTag := ""
			if sc.WasPrimary {
				primaryTag = " [原首选]"
			}
			fmt.Printf("  - @%-10s %-14s idx=%d resets=%s%s\n", sc.RoleID, sc.Launcher, sc.OriginalIdx, sc.ResetsAt, primaryTag)
		}
	}
	if len(state.SuspendedPurposes) > 0 {
		pkeys := make([]string, 0, len(state.SuspendedPurposes))
		for k := range state.SuspendedPurposes {
			pkeys = append(pkeys, k)
		}
		sort.Strings(pkeys)
		fmt.Printf("Persona 用途配置挂起待自动恢复（共 %d 项，额度重置后自动回切原配置）：\n", len(pkeys))
		for _, k := range pkeys {
			sp := state.SuspendedPurposes[k]
			fmt.Printf("  - %-18s %s -> %s resets=%s\n", sp.PurposeID, sp.OriginalLauncher, sp.ReplacementLauncher, sp.ResetsAt)
		}
	}
}
