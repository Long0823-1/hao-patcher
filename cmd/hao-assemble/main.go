// Command hao-assemble puts macOS 27 together from a staged kit into an image file, LOCAL/target.img, or into a
// dedicated APFS container beside the running system.
//
//	hao-assemble -volgroup PROGRAM [-finish KINDS] [-no-cryptex-cache] KIT LOCAL
//	hao-assemble -volgroup PROGRAM -container diskN -confirm-container diskN -esp diskNsM KIT LOCAL
//
// KIT is the staged folder with its file list, checked before staging and building.
// LOCAL is new or empty, or a previous run's LOCAL: when LOCAL/work/build.json records a failed run that can be
// continued (the same configuration, stopped at a resumable layer — group-volumes included, its volumes verified
// against the record before anything is written — or stopped in posts or efi-bundle with its snapshot recorded,
// in which case it resumes after the snapshot and the ESP-writing posts run again), the run resumes where that
// one stopped instead of starting again. Without -container, nothing but the new image file is written to as a
// disk. With it, the named container (which must hold no system of its own, unless it is the failed run's own)
// is assembled into and the disk's existing ESP is kept, mounted as found when it already is: nothing is erased and no partition table is rewritten.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"time"

	"github.com/lythka/hao/core/work"
	_ "github.com/lythka/hao/internal/register"
	"github.com/lythka/hao/plan/assemble"
	"github.com/lythka/hao/plan/jobs"
)

func main() { os.Exit(run()) }

// options is one hao-assemble invocation, parsed and checked before anything is read or written.
type options struct {
	volgroup string
	finish   string
	noCache  bool
	// container is a dedicated APFS container beside the running system ("disk5"); esp is the existing ESP
	// partition on its disk ("disk0s1"). Empty container: the image LOCAL/target.img, as before.
	container string
	esp       string
	kit       string
	local     string
}

var (
	containerName = regexp.MustCompile(`^disk[0-9]+$`)
	partitionName = regexp.MustCompile(`^disk[0-9]+s[0-9]+$`)
)

// bare turns /dev/disk5 and /dev/rdisk5 into disk5, as the assembler's own Normalize does.
func bare(name string) string {
	if s, ok := strings.CutPrefix(name, "/dev/r"); ok {
		return s
	}
	return strings.TrimPrefix(name, "/dev/")
}

// parseOptions reads ARGS. A container target needs its name typed again as confirmation and the existing ESP
// named; a confirmation or ESP without a container, and finish steps with a container, are refused here, before
// the kit is even read.
func parseOptions(args []string, output io.Writer) (*options, error) {
	fs := flag.NewFlagSet("hao-assemble", flag.ContinueOnError)
	fs.SetOutput(output)
	o := &options{}
	confirm := fs.String("confirm-container", "", "the container's name once more, as confirmation")
	fs.StringVar(&o.volgroup, "volgroup", "", "our program that groups System and Data (release/build/build volgroup)")
	fs.StringVar(&o.finish, "finish", "", "what is left to the target: firmlinks,snapshot (image only)")
	fs.BoolVar(&o.noCache, "no-cryptex-cache", false, "neither reuse nor store sealed cryptex images")
	fs.StringVar(&o.container, "container", "", "a dedicated APFS container beside the running system (diskN) to assemble into, instead of LOCAL/target.img")
	fs.StringVar(&o.esp, "esp", "", "the existing ESP partition on the container's disk (diskNsM); it is kept, not overwritten")
	if err := fs.Parse(args); err != nil {
		return nil, err
	}
	if fs.NArg() != 2 {
		fs.Usage()
		return nil, errors.New("hao-assemble KIT LOCAL")
	}
	o.kit, o.local = fs.Arg(0), fs.Arg(1)
	o.container, o.esp = bare(o.container), bare(o.esp)
	switch {
	case o.container == "":
		if *confirm != "" || o.esp != "" {
			return nil, errors.New("a container confirmation or ESP partition needs a container")
		}
	case !containerName.MatchString(o.container):
		return nil, fmt.Errorf("container %q: a whole APFS container, diskN", o.container)
	case bare(*confirm) != o.container:
		return nil, fmt.Errorf("not confirmed: -confirm-container must be %s", o.container)
	case o.esp == "":
		return nil, errors.New("a container target needs the existing ESP partition named with -esp")
	case !partitionName.MatchString(o.esp):
		return nil, fmt.Errorf("ESP %q: a partition, diskNsM", o.esp)
	case o.finish != "":
		return nil, errors.New("finish steps are for an image file: an assembly onto a container finishes there")
	}
	return o, nil
}

func run() int {
	o, err := parseOptions(os.Args[1:], os.Stderr)
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 2
		}
		return fail(err)
	}
	dir, err1 := filepath.Abs(o.kit)
	local, err2 := filepath.Abs(o.local)
	program, err3 := filepath.Abs(o.volgroup)
	for _, err := range []error{err1, err2, err3} {
		if err != nil {
			return fail(err)
		}
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	kit, err := assemble.ReadKit(dir)
	if err != nil {
		return fail(err)
	}
	// nil: the kit is compared with the list made when it was staged, before staging and again before building
	var check func(context.Context, *work.Report) error
	var made *assemble.Local
	const copies work.StepID = "copies"
	plan := work.Plan{Title: "Copying the kit's programs", Steps: []work.Step{{ID: copies, Name: "The kit's programs"}}}
	if err := follow(jobs.Begin(ctx, plan, func(r *jobs.Run) error {
		return r.Step(copies, func(sctx context.Context, rep *work.Report) (err error) {
			// the build below needs what Stage starts (it keeps this Mac awake) after this step has ended
			made, err = assemble.Staging{Kit: kit, Local: local, Runner: assemble.System{}, CheckKit: check}.Stage(context.WithoutCancel(sctx), rep)
			return err
		})
	})); err != nil {
		return fail(err)
	}
	r := assemble.Rendering{Local: made.Dir, NoCryptexCache: o.noCache}
	if o.container != "" {
		r.Container, r.ConfirmContainer, r.ESPPartition = o.container, o.container, o.esp
	}
	if o.finish != "" {
		r.Finish = strings.Split(o.finish, ",")
	}
	config, err := kit.Render(r)
	if err == nil {
		err = config.WriteConfig(filepath.Join(made.Dir, "config.json"))
	}
	if err != nil {
		return fail(err)
	}
	prior, afterSnapshot, resumeNote, err := autoPrior(config)
	if err != nil {
		return fail(err)
	}
	if prior != nil {
		fmt.Printf("resuming the failed run in %s at %s\n", prior.Work, resumeNote)
	} else if resumeNote != "" {
		fmt.Printf("not resuming the earlier run (%s); starting again\n", resumeNote)
	}
	b := &assemble.Build{Config: config, Runner: assemble.System{}, Environ: made.Environ, VolGroup: program, CheckKit: check, Prior: prior, AfterSnapshot: afterSnapshot}
	if plan, err = b.Plan(); err != nil {
		return fail(err)
	}
	if err := follow(jobs.Begin(ctx, plan, b.Run)); err != nil {
		return fail(err)
	}
	return 0
}

// autoPrior is the failed run to resume, from LOCAL/work/build.json (the configuration's work folder), when there
// is one and ResumePoint lets this configuration continue it: the same kit configuration, stopped at a resumable
// layer, or stopped in posts or efi-bundle with its snapshot recorded (afterSnapshot: it goes on after the
// snapshot, the completed posts kept except the ESP-writing ones, which run again). The note is the layer it
// resumes at, or why an earlier run is not resumed (it then starts again, and the assembler's own refusals
// still guard the target: an unrelated record, another kit's configuration or a snapshot that cannot be
// verified is never resumed). No record at all is a fresh start, with no note. A record that cannot be read
// is an error: starting again over it would move aside what nobody could confirm.
func autoPrior(config *assemble.Config) (*assemble.Prior, bool, string, error) {
	if _, err := os.Stat(filepath.Join(config.Work, "build.json")); errors.Is(err, os.ErrNotExist) {
		return nil, false, "", nil
	} else if err != nil {
		return nil, false, "", err
	}
	prior, err := assemble.ReadPrior(config.Work)
	if err != nil {
		return nil, false, "", err
	}
	at, err := assemble.ResumePoint(config, prior, false)
	if err == nil {
		return prior, false, assemble.Layers[at].Name, nil
	}
	at, afterErr := assemble.ResumePoint(config, prior, true)
	if afterErr == nil {
		note := assemble.Layers[at].Name + " (after the snapshot"
		if assemble.Layers[at].Name == "posts" {
			note += "; ESP-writing posts run again"
		}
		return prior, true, note + ")", nil
	}
	// Neither form resumes: say why in the terms that stopped it. A posts/efi-bundle record
	// without a recorded snapshot is refused for that, not for the posts having started.
	if strings.Contains(afterErr.Error(), "recorded no snapshot") {
		return nil, false, afterErr.Error(), nil
	}
	return nil, false, err.Error(), nil
}

// follow prints the job's steps and its log until it ends.
func follow(j *jobs.Job) error {
	names, began := map[work.StepID]string{}, map[work.StepID]time.Time{}
	for batch := range j.Events() {
		for _, e := range batch {
			switch e := e.(type) {
			case work.Began:
				for _, s := range e.Plan.Steps {
					names[s.ID] = s.Name
				}
			case work.Start:
				began[e.Step] = e.At
				fmt.Printf("== %s %s (%s)\n", e.At.Format("15:04:05"), names[e.Step], e.Step)
			case work.End:
				fmt.Printf("== %s %s: %s, %.1f s %s\n", e.At.Format("15:04:05"), names[e.Step], e.State, e.At.Sub(began[e.Step]).Seconds(), e.Note)
			case work.Line:
				fmt.Println(e.Text)
			}
		}
	}
	return j.Wait()
}

func fail(err error) int {
	fmt.Fprintln(os.Stderr, "hao-assemble:", err)
	if s, ok := err.(*work.Stop); ok {
		fmt.Fprintln(os.Stderr, "  state:", s.Left)
	}
	return 1
}
