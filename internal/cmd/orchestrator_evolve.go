package cmd

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/spf13/cobra"

	"github.com/steveyegge/gastown/internal/orchestrator/evolution"
	"github.com/steveyegge/gastown/internal/workspace"
)

var (
	evolveTownRoot           string
	evolveRepoDir            string
	evolveBaseRef            string
	evolveWindowDays         int
	evolveMinHits            int
	evolveFormat             string
	evolveOutputPath         string
	evolveFixturesDir        string
	evolveAllFixtures        bool
	evolveRepeat             int
	evolveRequireImprovement bool
)

var orchestratorEvolveCmd = &cobra.Command{
	Use:   "evolve",
	Short: "Level 2 workflow self-improvement (mine, check-diff, eval)",
	Long: `Eval-gated prompt and coding standard evolution for Gas Town workflows.

Subcommands:
  mine        Mine .events.jsonl rework hotspots and Level 1 learning graduation candidates
  check-diff  Run deterministic allowlist and byte/line budget guardrails on git diff
  eval        Run baseline vs. candidate fixture evaluation using internal/llm + models.json`,
}

var orchestratorEvolveMineCmd = &cobra.Command{
	Use:   "mine",
	Short: "Mine workflow rework hotspots and learning graduation candidates",
	RunE: func(cmd *cobra.Command, args []string) error {
		townRoot := strings.TrimSpace(evolveTownRoot)
		if townRoot == "" {
			var err error
			townRoot, err = workspace.FindFromCwdOrError()
			if err != nil {
				return err
			}
		}

		report, err := evolution.Mine(evolution.MineOptions{
			TownRoot:          townRoot,
			WindowDays:        evolveWindowDays,
			MinGraduationHits: evolveMinHits,
		})
		if err != nil {
			return err
		}

		var out string
		if strings.EqualFold(evolveFormat, "json") {
			b, err := json.MarshalIndent(report, "", "  ")
			if err != nil {
				return err
			}
			out = string(b) + "\n"
		} else {
			out = report.FormatMarkdown()
		}

		return writeEvolveOutput(out, evolveOutputPath)
	},
}

var orchestratorEvolveCheckDiffCmd = &cobra.Command{
	Use:   "check-diff",
	Short: "Validate git diff against Level 2 allowlist and size budgets",
	RunE: func(cmd *cobra.Command, args []string) error {
		repoDir, err := resolveEvolveRepoDir(evolveRepoDir)
		if err != nil {
			return err
		}

		res, err := evolution.CheckRepoDiff(repoDir, evolveBaseRef)
		if err != nil {
			return err
		}

		if strings.EqualFold(evolveFormat, "json") {
			b, err := json.MarshalIndent(res, "", "  ")
			if err != nil {
				return err
			}
			fmt.Println(string(b))
		} else {
			if res.OK {
				fmt.Printf("OK: %d changed file(s) passed Level 2 allowlist and budget guardrails.\n", len(res.ChangedFiles))
			} else {
				fmt.Printf("FAIL: %d guardrail violation(s):\n", len(res.Violations))
				for _, v := range res.Violations {
					fmt.Printf("  - %s [%s]: %s\n", v.Path, v.Rule, v.Detail)
				}
			}
		}

		if !res.OK {
			return fmt.Errorf("guardrail check failed with %d violation(s)", len(res.Violations))
		}
		return nil
	},
}

var orchestratorEvolveEvalCmd = &cobra.Command{
	Use:   "eval",
	Short: "Run baseline vs. candidate fixture evaluation using internal/llm",
	RunE: func(cmd *cobra.Command, args []string) error {
		repoDir, err := resolveEvolveRepoDir(evolveRepoDir)
		if err != nil {
			return err
		}

		sc, err := evolution.RunEval(context.Background(), evolution.EvalConfig{
			RepoDir:            repoDir,
			BaseRef:            evolveBaseRef,
			ExtraFixtureDir:    evolveFixturesDir,
			AllFixtures:        evolveAllFixtures,
			Repeat:             evolveRepeat,
			RequireImprovement: evolveRequireImprovement,
		})
		if err != nil {
			return err
		}

		var out string
		if strings.EqualFold(evolveFormat, "json") {
			b, err := json.MarshalIndent(sc, "", "  ")
			if err != nil {
				return err
			}
			out = string(b) + "\n"
		} else {
			out = sc.FormatMarkdown()
		}

		if err := writeEvolveOutput(out, evolveOutputPath); err != nil {
			return err
		}
		if !sc.Passed {
			return fmt.Errorf("eval gate failed: %s", sc.FailureReason)
		}
		return nil
	},
}

func resolveEvolveRepoDir(explicit string) (string, error) {
	if strings.TrimSpace(explicit) != "" {
		return filepath.Abs(explicit)
	}
	return os.Getwd()
}

func writeEvolveOutput(content, outputPath string) error {
	if strings.TrimSpace(outputPath) != "" {
		if err := os.MkdirAll(filepath.Dir(outputPath), 0755); err != nil {
			return fmt.Errorf("create output directory: %w", err)
		}
		if err := os.WriteFile(outputPath, []byte(content), 0644); err != nil {
			return fmt.Errorf("write output file: %w", err)
		}
	}
	fmt.Print(content)
	return nil
}

func init() {
	orchestratorEvolveMineCmd.Flags().StringVar(&evolveTownRoot, "town-root", "", "Town root (default: workspace from cwd)")
	orchestratorEvolveMineCmd.Flags().IntVar(&evolveWindowDays, "window-days", evolution.DefaultWindowDays, "Lookback window in days for .events.jsonl (0 = all)")
	orchestratorEvolveMineCmd.Flags().IntVar(&evolveMinHits, "min-hits", evolution.DefaultMinGraduationHits, "Minimum learning hits to flag for graduation")
	orchestratorEvolveMineCmd.Flags().StringVar(&evolveFormat, "format", "markdown", "Output format: markdown or json")
	orchestratorEvolveMineCmd.Flags().StringVar(&evolveOutputPath, "output", "", "Optional path to write report")

	orchestratorEvolveCheckDiffCmd.Flags().StringVar(&evolveRepoDir, "repo", "", "Gastown git repo directory (default: cwd)")
	orchestratorEvolveCheckDiffCmd.Flags().StringVar(&evolveBaseRef, "base", "HEAD", "Git base ref to diff against")
	orchestratorEvolveCheckDiffCmd.Flags().StringVar(&evolveFormat, "format", "markdown", "Output format: markdown or json")

	orchestratorEvolveEvalCmd.Flags().StringVar(&evolveRepoDir, "repo", "", "Gastown git repo directory (default: cwd)")
	orchestratorEvolveEvalCmd.Flags().StringVar(&evolveBaseRef, "base", "HEAD", "Git base ref for baseline assets")
	orchestratorEvolveEvalCmd.Flags().StringVar(&evolveFixturesDir, "fixtures-dir", "", "Optional directory with additional *.yaml fixtures")
	orchestratorEvolveEvalCmd.Flags().BoolVar(&evolveAllFixtures, "all", false, "Evaluate all fixtures, not only those matching changed assets")
	orchestratorEvolveEvalCmd.Flags().IntVar(&evolveRepeat, "repeat", 1, "Repetitions per fixture for consistency")
	orchestratorEvolveEvalCmd.Flags().BoolVar(&evolveRequireImprovement, "require-improvement", false, "Fail unless candidate strictly improves over baseline")
	orchestratorEvolveEvalCmd.Flags().StringVar(&evolveFormat, "format", "markdown", "Output format: markdown or json")
	orchestratorEvolveEvalCmd.Flags().StringVar(&evolveOutputPath, "output", "", "Optional path to write scorecard")

	orchestratorEvolveCmd.AddCommand(orchestratorEvolveMineCmd)
	orchestratorEvolveCmd.AddCommand(orchestratorEvolveCheckDiffCmd)
	orchestratorEvolveCmd.AddCommand(orchestratorEvolveEvalCmd)
	orchestratorCmd.AddCommand(orchestratorEvolveCmd)
}
