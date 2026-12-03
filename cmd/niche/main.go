package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"syscall"
	"time"
)

var errQuietHealthcheck = errors.New("cache is not ready")

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	err := run(ctx, os.Args[1:])
	stop()
	if err != nil {
		if !errors.Is(err, errQuietHealthcheck) {
			fmt.Fprintf(os.Stderr, "niche: %v\n", err)
		}
		os.Exit(1)
	}
}

func run(ctx context.Context, args []string) error {
	command := "serve"
	if len(args) > 0 {
		command, args = args[0], args[1:]
	}
	flags := flag.NewFlagSet("niche "+command, flag.ContinueOnError)
	var action func(context.Context) error
	switch command {
	case "--help", "-h":
		fmt.Println("Usage: niche serve | healthcheck [--quiet] | stats | writer <create|list|revoke>")
		return nil
	case "writer":
		if err := applyProcessIdentity(false); err != nil {
			return err
		}
		return writerCommand(ctx, args)
	case "serve":
		action = serve
	case "stats":
		action = printStats
	case "healthcheck":
		quiet := flags.Bool("quiet", false, "report readiness through the exit code only")
		action = func(ctx context.Context) error { return checkHealth(ctx, *quiet) }
	default:
		return fmt.Errorf("unknown command %q; see niche --help", command)
	}
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	if flags.NArg() != 0 {
		return fmt.Errorf("unexpected arguments to %s", command)
	}

	if err := applyProcessIdentity(command == "serve"); err != nil {
		return err
	}
	return action(ctx)
}

func checkHealth(ctx context.Context, quiet bool) error {
	if !cacheReady(ctx) {
		if quiet {
			return errQuietHealthcheck
		}
		return errors.New("cache is not ready")
	}
	if !quiet {
		fmt.Println("ready")
	}
	return nil
}

func printStats(ctx context.Context) error {
	if !cacheReady(ctx) {
		return errors.New("cache is not ready")
	}
	password, err := loadPassword(rootPasswordEnv, defaultRootFile, false)
	if err != nil {
		return err
	}
	client, err := s3Client(rootUser, password)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	objects, size, err := cacheUsage(ctx, client)
	if err != nil {
		return err
	}
	fmt.Printf("%s: %d objects, %d bytes\n", bucket, objects, size)
	return printGCReport()
}
