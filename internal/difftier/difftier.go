package difftier

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
)

// Tier represents deterministic engineering review risk level: S (light), M (standard), L (high-risk).
type Tier string

const (
	TierS Tier = "S"
	TierM Tier = "M"
	TierL Tier = "L"
)

// FileStat summarizes per-file git diff line counts.
type FileStat struct {
	Path      string `json:"path"`
	Additions int    `json:"additions"`
	Deletions int    `json:"deletions"`
}

// Report describes the deterministic classification and recommended verification gates.
type Report struct {
	Tier             Tier     `json:"tier"`
	FilesChanged     int      `json:"files_changed"`
	Additions        int      `json:"additions"`
	Deletions        int      `json:"deletions"`
	HighRiskPaths    []string `json:"high_risk_paths,omitempty"`
	Reasons          []string `json:"reasons"`
	RecommendedGates []string `json:"recommended_gates"`
}

var (
	highRiskPathRe = regexp.MustCompile(
		`(?i)(?:^|[/._-])(` +
			`payments?|refunds?|wallets?|ledgers?|balances?|settle(?:ment)?|billing|invoices?|deposits?|payouts?|withdrawals?|` +
			`auth(?:entication|orization)?|login|tokens?|jwt|permissions?|rbac|secrets?|crypto|vault|` +
			`migrations?|prisma|schema|deploy(?:ment)?|dockerfile|k8s|helm|prod(?:uction)?|config\.json` +
			`)(?:$|[/._-])|\.sql$`,
	)
	highRiskDiffRe = regexp.MustCompile(
		`(?i)\b(balance|refund|settlement|account_ledger|transaction|rollback|` +
			`DROP\s+TABLE|ALTER\s+TABLE|DELETE\s+FROM|TRUNCATE\s+TABLE|` +
			`password|api_key|private_key|secret_key)\b`,
	)
	docsOrTrivialRe = regexp.MustCompile(`(?i)\.(md|txt|rst|svg|png|jpg|jpeg|gif|ico|gitignore|editorconfig)$`)
	apiContractRe   = regexp.MustCompile(`(?i)(?:^|[/._-])(controller|route|router|openapi|swagger|dto|proto|contract|handler)(?:$|[/._-])`)
	validRefRe      = regexp.MustCompile(`^[A-Za-z0-9._/@~^{}-]{1,128}$`)
)

// Classify evaluates file stats and optional unified diff text into deterministic S / M / L tiers.
// Zero LLM calls; pure static risk classification.
func Classify(files []FileStat, diffText string) Report {
	var totalAdd, totalDel int
	var highPaths []string
	allDocsOrTrivial := len(files) > 0
	touchesContract := false
	seenHigh := map[string]bool{}

	for _, f := range files {
		totalAdd += f.Additions
		totalDel += f.Deletions
		norm := filepath.ToSlash(strings.TrimSpace(f.Path))
		if norm == "" {
			continue
		}
		if !docsOrTrivialRe.MatchString(norm) {
			allDocsOrTrivial = false
		}
		if highRiskPathRe.MatchString(norm) && !seenHigh[norm] {
			seenHigh[norm] = true
			highPaths = append(highPaths, norm)
		}
		if apiContractRe.MatchString(norm) {
			touchesContract = true
		}
	}

	totalLines := totalAdd + totalDel
	var reasons []string
	tier := TierM

	// High-risk (L) triggers take strict precedence.
	if len(highPaths) > 0 {
		tier = TierL
		reasons = append(reasons, fmt.Sprintf("命中高危路径（资金/权限/迁移/SQL/配置）：%s", strings.Join(highPaths[:min(len(highPaths), 4)], ", ")))
	}
	if matches := highRiskDiffRe.FindAllString(diffText, 4); len(matches) > 0 {
		tier = TierL
		reasons = append(reasons, fmt.Sprintf("diff 命中高危关键字：%s", strings.Join(uniqueStrings(matches), ", ")))
	}
	if len(files) > 15 || totalLines > 400 {
		tier = TierL
		reasons = append(reasons, fmt.Sprintf("变更体量较大（%d 文件 / %d 行）", len(files), totalLines))
	}

	// Small (S) classification only when zero L triggers and bounded low-risk scope.
	if tier != TierL {
		if len(files) == 0 {
			tier = TierS
			reasons = append(reasons, "无代码改动")
		} else if allDocsOrTrivial && totalLines <= 300 {
			tier = TierS
			reasons = append(reasons, "纯文档或静态资源改动")
		} else if !touchesContract && len(files) <= 3 && totalLines <= 80 {
			tier = TierS
			reasons = append(reasons, fmt.Sprintf("小范围孤立代码改动（%d 文件 / %d 行，未触及接口契约）", len(files), totalLines))
		} else {
			tier = TierM
			if touchesContract {
				reasons = append(reasons, "涉及接口路由/契约文件，按标准档核验")
			} else {
				reasons = append(reasons, fmt.Sprintf("常规功能或修复变更（%d 文件 / %d 行）", len(files), totalLines))
			}
		}
	}

	gates := recommendedGates(tier)
	return Report{
		Tier:             tier,
		FilesChanged:     len(files),
		Additions:        totalAdd,
		Deletions:        totalDel,
		HighRiskPaths:    highPaths,
		Reasons:          reasons,
		RecommendedGates: gates,
	}
}

func recommendedGates(t Tier) []string {
	switch t {
	case TierS:
		return []string{"基础 lint / 语法检查", "受影响单测快速回归（可跳过双人重审）"}
	case TierL:
		return []string{"全量编译与 -race 单测", "真实本地端到端与对抗反例验证", "双视角异构红队终审（@review1 + @review2）", "零泄露门禁与回滚方案核验"}
	default:
		return []string{"编译、lint 与模块单测", "异构逐行 Diff Review", "本地主链路与异常分支实测"}
	}
}

// ClassifyGitRepo runs read-only `git diff` in repoDir between baseRef and headRef (default HEAD vs working tree when baseRef empty).
func ClassifyGitRepo(ctx context.Context, repoDir, baseRef, headRef string) (Report, error) {
	if strings.TrimSpace(repoDir) == "" {
		return Report{}, errors.New("缺少仓库目录")
	}
	absRepo, err := filepath.Abs(strings.TrimSpace(repoDir))
	if err != nil {
		return Report{}, fmt.Errorf("仓库目录无效：%v", err)
	}
	var rangeArgs []string
	if strings.TrimSpace(baseRef) != "" {
		if !validRefRe.MatchString(baseRef) || strings.HasPrefix(baseRef, "-") {
			return Report{}, fmt.Errorf("非法的 base ref：%q", baseRef)
		}
		if strings.TrimSpace(headRef) != "" {
			if !validRefRe.MatchString(headRef) || strings.HasPrefix(headRef, "-") {
				return Report{}, fmt.Errorf("非法的 head ref：%q", headRef)
			}
			rangeArgs = []string{baseRef + "..." + headRef}
		} else {
			rangeArgs = []string{baseRef}
		}
	}

	numArgs := append([]string{"-C", absRepo, "diff", "--numstat"}, rangeArgs...)
	numOut, err := exec.CommandContext(ctx, "git", numArgs...).Output()
	if err != nil {
		return Report{}, fmt.Errorf("git diff --numstat 失败：%v", err)
	}
	files := ParseNumstat(string(numOut))

	diffArgs := append([]string{"-C", absRepo, "diff", "--unified=0"}, rangeArgs...)
	diffOut, _ := exec.CommandContext(ctx, "git", diffArgs...).Output()
	diffStr := string(diffOut)
	if len(diffStr) > 256*1024 {
		diffStr = diffStr[:256*1024]
	}
	return Classify(files, diffStr), nil
}

// ParseNumstat parses `git diff --numstat` output lines into FileStat records.
func ParseNumstat(raw string) []FileStat {
	var out []FileStat
	for _, line := range strings.Split(raw, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		parts := strings.SplitN(line, "\t", 3)
		if len(parts) < 3 {
			continue
		}
		add, _ := strconv.Atoi(parts[0])
		del, _ := strconv.Atoi(parts[1])
		out = append(out, FileStat{
			Path:      strings.TrimSpace(parts[2]),
			Additions: add,
			Deletions: del,
		})
	}
	return out
}

func uniqueStrings(in []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, s := range in {
		k := strings.ToLower(strings.TrimSpace(s))
		if k != "" && !seen[k] {
			seen[k] = true
			out = append(out, strings.TrimSpace(s))
		}
	}
	return out
}
