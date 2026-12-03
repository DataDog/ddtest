package cmd

import (
	"encoding/json"
	"fmt"
	"github.com/DataDog/ddtest/internal/constants"
	"github.com/DataDog/ddtest/internal/environment"
	"github.com/DataDog/ddtest/internal/git"
	"github.com/spf13/cobra"
	"os"
	"path/filepath"
)

func planCheckout() (git.LocalGitData, error) {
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
		return git.LocalGitData{}, fmt.Errorf("run select from the repository root")
	}

	selected := environment.GetGitCheckoutTags()
	metadata.RepositoryURL = selected[constants.GitRepositoryURL]
	metadata.CommitSha = selected[constants.GitCommitSHA]
	return metadata, nil
}

func writeSelection(cmd *cobra.Command, output string, selection any) error {
	data, err := json.MarshalIndent(selection, "", "  ")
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
