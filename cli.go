package gogpupodguard

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"math"
	"os"
	"time"
)

// Run executes the podguard CLI and returns the process exit code.
func Run(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		fmt.Fprintln(stderr, "usage: podguard run|recover|list|cost [flags]")
		return 1
	}
	switch args[0] {
	case "run":
		return runCLI(ctx, args[1:], stdout, stderr)
	case "recover":
		return recoverCLI(ctx, args[1:], stdout, stderr)
	case "list":
		return listCLI(ctx, args[1:], stdout, stderr)
	case "cost":
		return costCLI(ctx, args[1:], stdout, stderr)
	default:
		fmt.Fprintf(stderr, "unknown subcommand %q\n", args[0])
		return 1
	}
}

func runCLI(ctx context.Context, args []string, stdout, stderr io.Writer) (code int) {
	fs := flag.NewFlagSet("run", flag.ContinueOnError)
	fs.SetOutput(stderr)
	providerName := fs.String("provider", "simulated", "provider: simulated|runpod")
	maxUSD := fs.Float64("max-usd", 0, "maximum total spend in USD")
	maxMinutes := fs.Int("max-minutes", 0, "maximum wall-clock minutes")
	maxHourlyUSD := fs.Float64("max-hourly-usd", 0, "refuse pods with higher hourly price")
	maxReadyMinutes := fs.Int("max-ready-minutes", 15, "maximum minutes to wait for the pod to become ready")
	journalPath := fs.String("journal", "podguard.journal", "journal file path")
	baseURL := fs.String("base-url", DefaultRunPodBaseURL, "RunPod API base URL")
	gpuTypeID := fs.String("gpu-type-id", "", "RunPod GPU type ID")
	imageName := fs.String("image-name", "", "RunPod container image name")
	if err := fs.Parse(args); err != nil {
		return 1
	}
	command := fs.Args()
	if len(command) == 0 {
		fmt.Fprintln(stderr, "no command after --")
		return 1
	}
	const maxWholeMinutes = math.MaxInt64 / int64(time.Minute)
	if !validLimit(*maxUSD) || !validLimit(*maxHourlyUSD) ||
		*maxMinutes < 0 || int64(*maxMinutes) > maxWholeMinutes ||
		*maxReadyMinutes < 1 || int64(*maxReadyMinutes) > maxWholeMinutes {
		fmt.Fprintln(stderr, "gogpupodguard: a limit is out of range")
		return 1
	}
	provider, err := newProvider(*providerName, *baseURL, *gpuTypeID, *imageName)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	if *providerName == "runpod" && (*gpuTypeID == "" || *imageName == "") {
		fmt.Fprintln(stderr, "gogpupodguard: --gpu-type-id and --image-name are required for runpod provider")
		return 1
	}
	if *maxUSD == 0 && *maxMinutes == 0 {
		fmt.Fprintln(stderr, "warning: no --max-usd or --max-minutes: the pod runs until the command ends")
	}
	journal, err := OpenJournal(*journalPath)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	defer func() { code = closeJournal(journal, stderr, code) }()
	guard := NewGuard(provider, journal)
	guard.MaxUSD = *maxUSD
	guard.MaxMinutes = time.Duration(*maxMinutes) * time.Minute
	guard.MaxHourlyUSD = *maxHourlyUSD
	guard.MaxReadyWait = time.Duration(*maxReadyMinutes) * time.Minute
	code, runErr := guard.Run(ctx, command, stdout, stderr)
	if runErr != nil {
		fmt.Fprintln(stderr, runErr)
		// Codes 3 (limit reached) and 4 (delete failed) speak for themselves;
		// any other error without an exit code must not look like success.
		if code == 0 {
			code = 1
		}
	}
	return code
}

// closeJournal closes journal and returns the exit code, which stops being zero
// when the journal could not be closed.
func closeJournal(journal *Journal, stderr io.Writer, code int) int {
	if err := journal.Close(); err != nil {
		fmt.Fprintln(stderr, err)
		if code == 0 {
			return 1
		}
	}
	return code
}

func recoverCLI(ctx context.Context, args []string, stdout, stderr io.Writer) (code int) {
	fs := flag.NewFlagSet("recover", flag.ContinueOnError)
	fs.SetOutput(stderr)
	providerName := fs.String("provider", "simulated", "provider: simulated|runpod")
	journalPath := fs.String("journal", "podguard.journal", "journal file path")
	baseURL := fs.String("base-url", DefaultRunPodBaseURL, "RunPod API base URL")
	gpuTypeID := fs.String("gpu-type-id", "", "RunPod GPU type ID (unused)")
	imageName := fs.String("image-name", "", "RunPod container image name (unused)")
	if err := fs.Parse(args); err != nil {
		return 1
	}
	provider, err := newProvider(*providerName, *baseURL, *gpuTypeID, *imageName)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	journal, err := OpenExistingJournal(*journalPath)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	defer func() { code = closeJournal(journal, stderr, code) }()
	if err := Recover(ctx, provider, journal); err != nil {
		fmt.Fprintln(stderr, err)
		if errors.Is(err, ErrDeleteFailed) {
			return 4
		}
		return 1
	}
	if _, err := fmt.Fprintln(stdout, "recovery complete"); err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	return 0
}

func listCLI(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("list", flag.ContinueOnError)
	fs.SetOutput(stderr)
	providerName := fs.String("provider", "simulated", "provider: simulated|runpod")
	jsonOut := fs.Bool("json", false, "output JSON")
	baseURL := fs.String("base-url", DefaultRunPodBaseURL, "RunPod API base URL")
	if err := fs.Parse(args); err != nil {
		return 1
	}
	provider, err := newProvider(*providerName, *baseURL, "", "")
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	pods, err := provider.List(ctx)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	if *jsonOut {
		if err := json.NewEncoder(stdout).Encode(pods); err != nil {
			fmt.Fprintln(stderr, err)
			return 1
		}
		return 0
	}
	if _, err := fmt.Fprintln(stdout, "ID\tNAME\tHOURLY\tREADY"); err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	for _, p := range pods {
		if _, err := fmt.Fprintf(stdout, "%s\t%s\t$%.2f/hr\t%v\n", p.ID, p.Name, p.HourlyUSD, p.Ready); err != nil {
			fmt.Fprintln(stderr, err)
			return 1
		}
	}
	return 0
}

func costCLI(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("cost", flag.ContinueOnError)
	fs.SetOutput(stderr)
	providerName := fs.String("provider", "simulated", "provider: simulated|runpod")
	jsonOut := fs.Bool("json", false, "output JSON")
	baseURL := fs.String("base-url", DefaultRunPodBaseURL, "RunPod API base URL")
	if err := fs.Parse(args); err != nil {
		return 1
	}
	provider, err := newProvider(*providerName, *baseURL, "", "")
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	pods, err := provider.List(ctx)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	total := 0.0
	for _, p := range pods {
		total += p.HourlyUSD
	}
	if *jsonOut {
		resp := struct {
			TotalHourlyUSD float64 `json:"total_hourly_usd"`
			PodCount       int     `json:"pod_count"`
		}{total, len(pods)}
		if err := json.NewEncoder(stdout).Encode(resp); err != nil {
			fmt.Fprintln(stderr, err)
			return 1
		}
		return 0
	}
	if _, err := fmt.Fprintf(stdout, "total hourly cost: $%.2f across %d pods\n", total, len(pods)); err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	return 0
}

func newProvider(kind, baseURL, gpuTypeID, imageName string) (Provider, error) {
	switch kind {
	case "simulated":
		return NewSimulated(), nil
	case "runpod":
		apiKey := os.Getenv("RUNPOD_API_KEY")
		if apiKey == "" {
			return nil, errors.New("gogpupodguard: RUNPOD_API_KEY environment variable is required for runpod provider")
		}
		rp := NewRunPod(baseURL, apiKey)
		rp.Template = RunPodPodTemplate{GPUTypeID: gpuTypeID, ImageName: imageName}
		return rp, nil
	default:
		return nil, fmt.Errorf("unknown provider %q", kind)
	}
}
