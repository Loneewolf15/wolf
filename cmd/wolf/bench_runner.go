package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/spf13/cobra"
)

var benchCmd = &cobra.Command{
	Use:   "bench",
	Short: "Format and display benchmark results",
	RunE: func(cmd *cobra.Command, args []string) error {
		outputFile, _ := cmd.Flags().GetString("output")

		projectRoot, err := os.Getwd()
		if err != nil {
			return fmt.Errorf("cannot determine working directory: %w", err)
		}

		benchPath := filepath.Join(projectRoot, "bench")
		if _, err := os.Stat(benchPath); os.IsNotExist(err) {
			return fmt.Errorf("bench directory not found. Please run this command from the project root")
		}

		targets := []string{"wolf", "c", "rust", "go", "node", "python"}
		
		var sb strings.Builder
		sb.WriteString("# Real-World Benchmark Results\n\n")
		sb.WriteString("100,000 requests across 150 concurrent workers.\n\n")
		sb.WriteString("| Language | Requests/sec | Avg Latency | Max Latency | Total Time |\n")
		sb.WriteString("|----------|--------------|-------------|-------------|------------|\n")
		
		for _, target := range targets {
			fileName := filepath.Join(benchPath, fmt.Sprintf("results_real_%s.txt", target))
			data, err := os.ReadFile(fileName)
			if err != nil {
				continue
			}
			
			lines := strings.Split(string(data), "\n")
			var reqs, avg, max, total string
			
			for _, line := range lines {
				if strings.HasPrefix(line, "Req/s:") {
					reqs = strings.TrimSpace(strings.TrimPrefix(line, "Req/s:"))
				} else if strings.HasPrefix(line, "Avg Latency:") {
					parts := strings.Split(line, ",")
					if len(parts) == 2 {
						avg = strings.TrimSpace(strings.TrimPrefix(parts[0], "Avg Latency:"))
						max = strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(parts[1]), "Max Latency:"))
					}
				} else if strings.HasPrefix(line, "Completed") {
					parts := strings.Split(line, "in ")
					if len(parts) == 2 {
						total = strings.TrimSpace(parts[1])
					}
				}
			}
			sb.WriteString(fmt.Sprintf("| **%s** | %s | %s | %s | %s |\n", strings.ToUpper(target), reqs, avg, max, total))
		}

		output := sb.String()

		if outputFile != "" {
			err := os.WriteFile(outputFile, []byte(output), 0644)
			if err != nil {
				return fmt.Errorf("failed to write output file: %w", err)
			}
			fmt.Printf("wolf bench: results written to %s\n", outputFile)
		} else {
			fmt.Println(output)
		}

		return nil
	},
}

func init() {
	benchCmd.Flags().StringP("output", "o", "", "Output file for markdown results")
}
