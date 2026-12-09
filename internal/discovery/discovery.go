package discovery

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

type Job struct {
	InputPath  string
	OutputPath string
}

var videoExt = map[string]struct{}{
	".mp4":  {},
	".mkv":  {},
	".mov":  {},
	".avi":  {},
	".wmv":  {},
	".webm": {},
	".m4v":  {},
	".flv":  {},
	".mpg":  {},
	".mpeg": {},
	".ts":   {},
}

func Discover(inputPath, outputDir, outputExt string) ([]Job, string, error) {
	inAbs, err := filepath.Abs(inputPath)
	if err != nil {
		return nil, "", fmt.Errorf("resolve input path: %w", err)
	}
	fi, err := os.Stat(inAbs)
	if err != nil {
		return nil, "", fmt.Errorf("stat input path: %w", err)
	}

	if outputExt == "" {
		outputExt = ".mp4"
	}
	if !strings.HasPrefix(outputExt, ".") {
		outputExt = "." + outputExt
	}
	if outputDir != "" {
		outputDir, err = filepath.Abs(outputDir)
		if err != nil {
			return nil, "", fmt.Errorf("resolve output dir: %w", err)
		}
	}

	if fi.IsDir() {
		useLocalConvertedDir := outputDir == ""
		if outputDir == "" {
			outputDir = filepath.Join(inAbs, "converted")
		}
		jobs, err := discoverDir(inAbs, outputDir, outputExt, useLocalConvertedDir)
		if err != nil {
			return nil, "", err
		}
		if !useLocalConvertedDir {
			if err := os.MkdirAll(outputDir, 0o755); err != nil {
				return nil, "", fmt.Errorf("create output dir: %w", err)
			}
		}
		for _, j := range jobs {
			if err := os.MkdirAll(filepath.Dir(j.OutputPath), 0o755); err != nil {
				return nil, "", fmt.Errorf("create output dir: %w", err)
			}
		}
		return jobs, inAbs, nil
	}

	if outputDir == "" {
		outputDir = filepath.Join(filepath.Dir(inAbs), "converted")
	}
	base := strings.TrimSuffix(filepath.Base(inAbs), filepath.Ext(inAbs)) + outputExt
	outPath := filepath.Join(outputDir, base)
	if outPath == inAbs {
		return nil, "", fmt.Errorf("output path %s would overwrite input file %s (use a different -output-dir or -output-ext)", outPath, inAbs)
	}
	if err := os.MkdirAll(outputDir, 0o755); err != nil {
		return nil, "", fmt.Errorf("create output dir: %w", err)
	}
	return []Job{{
		InputPath:  inAbs,
		OutputPath: outPath,
	}}, filepath.Dir(inAbs), nil
}

func discoverDir(inputDir, outputDir, outputExt string, useLocalConvertedDir bool) ([]Job, error) {
	jobs := make([]Job, 0, 64)
	outputSources := make(map[string]string)
	err := filepath.WalkDir(inputDir, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if !useLocalConvertedDir && path == outputDir && path != inputDir {
				return filepath.SkipDir
			}
			if d.Name() == "converted" {
				statusPath := filepath.Join(filepath.Dir(path), ".teleconvert_status.json")
				if _, err := os.Stat(statusPath); err == nil {
					return filepath.SkipDir
				} else if !os.IsNotExist(err) {
					return fmt.Errorf("stat status file %s: %w", statusPath, err)
				}
			}
			return nil
		}
		if _, ok := videoExt[strings.ToLower(filepath.Ext(d.Name()))]; !ok {
			return nil
		}
		var outPath string
		if useLocalConvertedDir {
			base := strings.TrimSuffix(d.Name(), filepath.Ext(d.Name())) + outputExt
			outPath = filepath.Join(filepath.Dir(path), "converted", base)
		} else {
			rel, err := filepath.Rel(inputDir, path)
			if err != nil {
				return err
			}
			outRel := strings.TrimSuffix(rel, filepath.Ext(rel)) + outputExt
			outPath = filepath.Join(outputDir, outRel)
		}
		if outPath == path {
			return fmt.Errorf("output path %s would overwrite input file %s (use a different -output-dir or -output-ext)", outPath, path)
		}
		if existingSource, exists := outputSources[outPath]; exists {
			return fmt.Errorf("output path collision: %s and %s both map to %s", existingSource, path, outPath)
		}
		outputSources[outPath] = path
		jobs = append(jobs, Job{InputPath: path, OutputPath: outPath})
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("discover videos: %w", err)
	}
	return jobs, nil
}
