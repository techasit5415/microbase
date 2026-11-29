package main

import (
	"fmt"
	"os"
	"strings"
)

func printStartupBanner(version, apiURL, adminURL, configPath, setupOTP string) {
	noColor := strings.TrimSpace(os.Getenv("NO_COLOR")) != ""
	c := func(code, text string) string {
		if noColor {
			return text
		}
		return code + text + "\033[0m"
	}

	fmt.Println()
	fmt.Printf("  %s %s\n", c("\033[1;36m", "Microbase"), c("\033[2m", version))
	fmt.Printf("  ├─ API      : %s\n", c("\033[32m", apiURL))
	fmt.Printf("  ├─ Admin UI : %s\n", c("\033[32m", adminURL))
	fmt.Printf("  ├─ Docs     : %s\n", c("\033[36m", "https://microbase.bornzi.com"))
	if configPath != "" {
		fmt.Printf("  └─ Config   : %s\n", c("\033[2m", configPath))
	} else {
		fmt.Printf("  └─ Config   : %s\n", c("\033[2m", "environment variables"))
	}

	if setupOTP != "" {
		grouped := setupOTP
		if len(setupOTP) == 8 {
			grouped = setupOTP[:4] + " " + setupOTP[4:]
		}
		fmt.Println()
		fmt.Println(c("\033[1;33m", "  ┌──────────────────────────────────────────────────────────┐"))
		fmt.Println(c("\033[1;33m", "  │  FIRST-TIME SUPERUSER SETUP  (expires in 5 minutes)      │"))
		fmt.Println(c("\033[1;33m", "  │                                                          │"))
		fmt.Printf("  %s  %-10s %s\n", c("\033[1;33m", "│"), "Open:", c("\033[1;36m", adminURL))
		fmt.Printf("  %s  %-10s %s  %s\n", c("\033[1;33m", "│"), "Setup OTP:", c("\033[1;32m", grouped), c("\033[2m", "("+setupOTP+")"))
		fmt.Println(c("\033[1;33m", "  └──────────────────────────────────────────────────────────┘"))
	}
	fmt.Println()
}
