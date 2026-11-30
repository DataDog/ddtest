package cmd

import (
	"encoding/json"
	"fmt"
	"github.com/DataDog/ddtest/internal/git"
	"github.com/spf13/cobra"
	"os"
	"path/filepath"
)

func describeCheckout() (git.LocalGitData, error) {
	metadata, err := git.GetLocalGitData()
	if err != nil {
		return git.LocalGitData{}, fmt.Errorf("read checkout metadata: %w", err)
	}
	cwd, err := os.Getwd()
	if err != nil {
		return git.LocalGitData{}, err
	}
	sourceRoot, err := filepath.EvalSymlinks(metadata.SourceRoot)
	if err != nil {
		return git.LocalGitData{}, err
	}
	cwd, err = filepath.EvalSymlinks(cwd)
	if err != nil {
		return git.LocalGitData{}, err
	}
	if cwd != sourceRoot {
		return git.LocalGitData{}, fmt.Errorf("run describe from the repository root")
	}

	return metadata, nil
}

func writeDescription(cmd *cobra.Command, output string, description any) error {
	data, err := json.MarshalIndent(description, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	if output != "" {
		if err := os.MkdirAll(filepath.Dir(output), 0755); err != nil {
			return err
		}
		if err := os.WriteFile(output, data, 0644); err != nil {
			return err
		}
	}
	_, err = cmd.OutOrStdout().Write(data)
	return err
}
