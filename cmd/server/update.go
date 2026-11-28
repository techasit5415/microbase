package main

import (
	"context"
	"fmt"

	"github.com/techasit5415/microbase/internal/services"
)

func runUpdateCommand(checkOnly bool, dryRun bool, targetTag string) error {
	ctx := context.Background()
	if checkOnly {
		res, err := services.CheckForUpdate(ctx, targetTag)
		if err != nil {
			return err
		}
		fmt.Printf("Current version : %s\n", res.CurrentVersion)
		fmt.Printf("Target release  : %s\n", res.LatestVersion)
		if !res.UpdateAvailable {
			fmt.Printf("You are already up to date (current %s >= latest %s).\n", res.CurrentVersion, res.LatestVersion)
		} else {
			fmt.Printf("Update available! Run 'microbase update --dry-run' to verify or 'microbase update --to %s' to install.\n", res.LatestVersion)
		}
		return nil
	}

	res, err := services.ApplyUpdate(ctx, targetTag, dryRun)
	if err != nil {
		return err
	}
	fmt.Printf("Current version : %s\n", res.CurrentVersion)
	fmt.Printf("Target release  : %s\n", res.TargetVersion)
	for _, step := range res.Steps {
		fmt.Printf("  ✓ %s\n", step)
	}
	if res.DryRun {
		fmt.Println("Dry-run complete (no files were modified).")
	} else if res.Updated {
		fmt.Printf("Successfully updated Microbase to %s! Restart the server to apply.\n", res.TargetVersion)
	}
	return nil
}
