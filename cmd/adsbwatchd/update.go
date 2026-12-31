package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"syscall"
	"time"

	"adsbwatch/internal/store"
	"adsbwatch/internal/update"
)

// cmdUpdate loads a new version, checks it and runs its installer. The settings page starts it as a service of its own
// (pi/adsbwatch_update@.service); it can be used in a terminal, too.
func cmdUpdate(args []string) error {
	fl := flag.NewFlagSet("update", flag.ExitOnError)
	wanted := fl.String("version", "", "version to install (default: the newest)")
	repair := fl.Bool("repair", false, "install again even if the newest version is installed already")
	runDir := fl.String("run_dir", update.DefaultRunDir, "folder for the progress (only for tests)")
	workDir := fl.String("work_dir", "/var/cache/adsbwatch_update", "folder for the package (only for tests)")
	program := fl.String("program", "/usr/local/bin/adsbwatchd", "the installed program (only for tests)")
	fl.Parse(args)
	if os.Geteuid() != 0 && *runDir == update.DefaultRunDir {
		return errors.New("please run with sudo: sudo adsbwatchd update")
	}
	// They end only the download. Afterwards the installer gets them as well, if they come from the terminal, and goes
	// back by itself; this program waits for it. Without a terminal to write to (SIGPIPE) both go on.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
	defer stop()
	pipe := make(chan os.Signal, 1)
	signal.Notify(pipe, syscall.SIGPIPE)
	u := &update.Updater{Version: version, Repair: *repair, RunDir: *runDir, WorkDir: *workDir, Program: *program,
		Free: store.FreeBytes, Out: os.Stdout, Install: runInstaller}
	err := u.Run(ctx, *wanted)
	if errors.Is(err, context.Canceled) {
		return errors.New("cancelled, nothing was changed")
	}
	if err == nil {
		fmt.Println("Done.")
	}
	return err
}

// runInstaller starts the installer of the new version. How it is called must stay the same for ever.
func runInstaller(script string, out io.Writer) error {
	c := exec.Command("bash", script, "--update")
	c.Stdout, c.Stderr = out, out
	c.WaitDelay = 10 * time.Second // should something it has started keep the output open
	return c.Run()
}
