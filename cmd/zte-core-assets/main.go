package main

import (
	"context"
	"log"
	"os"
	"time"

	"local/zte-u30air-tool/internal/services"
)

func main() {
	if len(os.Args) != 2 {
		log.Fatal("usage: zte-core-assets <module bin directory>")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 9*time.Minute)
	defer cancel()
	if err := services.BundleLatestCores(ctx, os.Args[1]); err != nil {
		log.Fatal(err)
	}
}
