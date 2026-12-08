package main

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
)

func importWarnings(path string, size int64, patterns []string) []string {
	var warnings []string
	parts := strings.Split(path, "/")
	sensitive := false
	for _, pattern := range patterns {
		if ok, _ := filepath.Match(pattern, path); ok {
			sensitive = true
			break
		}
		for _, part := range parts {
			if ok, _ := filepath.Match(pattern, part); ok {
				sensitive = true
				break
			}
		}
		if sensitive {
			break
		}
	}
	if sensitive {
		warnings = append(warnings, "sensitive")
	}
	if size >= 50<<20 {
		warnings = append(warnings, "large")
	}
	for _, part := range parts[:len(parts)-1] {
		if slices.Contains([]string{"node_modules", "build", "dist", "target", "__pycache__"}, part) {
			warnings = append(warnings, "build")
			break
		}
	}
	return warnings
}

const importNotice = "范围包含未版本化和 SVN 忽略的文件；请核对清单，按需调整 include 和 exclude。"

type importReport struct {
	Count    int
	Bytes    int64
	Sizes    map[string]int64
	Warnings map[string][]string
}

func (p *Project) importPreview(c Config, bounds []string, listFiles bool) importReport {
	report := importReport{Warnings: map[string][]string{}}
	if listFiles {
		report.Sizes = map[string]int64{}
	}
	p.walkSnapshot(p.root, c, bounds, func(path string, fi os.FileInfo) {
		if fi == nil {
			return
		}
		size := fi.Size()
		report.Count++
		report.Bytes += size
		if listFiles {
			report.Sizes[path] = size
		}
		if reasons := importWarnings(path, size, c.SensitivePatterns); len(reasons) > 0 {
			report.Warnings[path] = reasons
		}
	})
	return report
}
