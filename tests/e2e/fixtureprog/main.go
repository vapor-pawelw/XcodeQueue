// Command fixtureprog is the queued job program used by the XQ-18 end-to-end
// tests. It is a non-Apple binary, so the process supervisor can read its
// XQ_JOB_ID environment marker on macOS.
//
// Each argument is one step, executed in order:
//
//	note=ANY          no-op, lets tests pass arbitrary argv text
//	read=REL          read REL relative to the working directory into the record
//	say=TEXT          print TEXT and a newline to stdout
//	record=PATH       atomically write a JSON record of argv, cwd and reads
//	order=PATH        select the shared order log for begin and end
//	begin=LABEL       append "begin LABEL UNIXNANO" to the order log
//	end=LABEL         append "end LABEL UNIXNANO" to the order log
//	touch=PATH        create PATH
//	edit=REL          modify a tracked file in the fixture worktree
//	slot-output=TEXT  write TEXT to the same artifact name in each slot
//	onsignal=PATH     on SIGINT or SIGTERM, create PATH and exit 130
//	escape=PATH       start a detached child that waits for PATH
//	apple-pipe=FIFO   detach an Apple binary until the writer closes FIFO
//	relay=PATH        like escape, then leave a new child waiting for PATH.next
//	drain=PATH        start a detached child that exits shortly after launch
//	await=PATH        wait until PATH exists (at most two minutes, then exit 97)
//	sleep=DURATION    sleep
//	exit=N            exit with status N
//	run=PATH          run the remaining arguments as a command and write its
//	                  exit status, stdout and stderr to PATH as JSON
//
// The program writes nothing to stdout after an await, so it survives the
// worker that reads its output pipe being killed.
package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

type record struct {
	Argv      []string          `json:"argv"`
	Cwd       string            `json:"cwd"`
	PID       int               `json:"pid"`
	PGID      int               `json:"pgid"`
	JobID     string            `json:"job_id"`
	Reads     map[string]string `json:"reads"`
	Slot      string            `json:"slot,omitempty"`
	OutputDir string            `json:"output_dir,omitempty"`
}

type runResult struct {
	Argv   []string `json:"argv"`
	Exit   int      `json:"exit"`
	Stdout string   `json:"stdout"`
	Stderr string   `json:"stderr"`
}

const missing = "<missing>"

func main() {
	cwd, err := os.Getwd()
	if err != nil {
		fail("getwd: %v", err)
	}
	pgid, _ := syscall.Getpgid(0)
	rec := record{
		Argv: os.Args, Cwd: cwd, PID: os.Getpid(), PGID: pgid, JobID: os.Getenv("XQ_JOB_ID"),
		Slot: os.Getenv("XQ_BUILDER_SLOT"), OutputDir: os.Getenv("XQ_SLOT_OUTPUT_DIR"), Reads: map[string]string{},
	}
	var orderLog string
	args := os.Args[1:]
	for i := 0; i < len(args); i++ {
		kind, value, _ := strings.Cut(args[i], "=")
		switch kind {
		case "note":
		case "read":
			data, err := os.ReadFile(value)
			if err != nil {
				rec.Reads[value] = missing
			} else {
				rec.Reads[value] = string(data)
			}
		case "say":
			fmt.Println(value)
		case "record":
			data, _ := json.Marshal(rec)
			writeAtomic(value, data)
		case "order":
			orderLog = value
		case "begin", "end":
			f, err := os.OpenFile(orderLog, os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0o600)
			if err != nil {
				fail("order log: %v", err)
			}
			fmt.Fprintf(f, "%s %s %d\n", kind, value, time.Now().UnixNano())
			f.Close()
		case "touch":
			writeAtomic(value, []byte(strconv.Itoa(os.Getpid())))
		case "edit":
			writeAtomic(value, []byte("fixture change\n"))
		case "slot-output":
			if rec.OutputDir == "" {
				fail("slot output dir was not provided")
			}
			writeAtomic(filepath.Join(rec.OutputDir, "artifact"), []byte(value))
		case "onsignal":
			signals := make(chan os.Signal, 1)
			signal.Notify(signals, syscall.SIGINT, syscall.SIGTERM)
			go func(path string) {
				<-signals
				writeAtomic(path, []byte(strconv.Itoa(os.Getpid())))
				os.Exit(130)
			}(value)
		case "apple-pipe":
			input, err := os.Open(value)
			if err != nil {
				fail("open helper input: %v", err)
			}
			child := exec.Command("/bin/cat")
			child.Stdin = input
			child.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
			if err := child.Start(); err != nil {
				fail("apple-pipe: %v", err)
			}
			input.Close()
			writeAtomic(value+".pid", []byte(strconv.Itoa(child.Process.Pid)))
			child.Process.Release()
		case "escape", "drain", "relay":
			// A short-lived helper outside the command's session. It inherits
			// XQ_JOB_ID and exits on its own or at a file gate.
			step := "await=" + value
			if kind == "drain" {
				step = "sleep=60ms"
			}
			steps := []string{"touch=" + value + ".pid", step}
			if kind == "relay" {
				steps = append(steps, "escape="+value+".next", "await="+value+".next.pid")
			}
			child := exec.Command(os.Args[0], steps...)
			child.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
			if err := child.Start(); err != nil {
				fail("escape: %v", err)
			}
			child.Process.Release()
		case "await":
			deadline := time.Now().Add(2 * time.Minute)
			for {
				if _, err := os.Stat(value); err == nil {
					break
				}
				if time.Now().After(deadline) {
					os.Exit(97)
				}
				time.Sleep(10 * time.Millisecond)
			}
		case "sleep":
			d, err := time.ParseDuration(value)
			if err != nil {
				fail("sleep: %v", err)
			}
			time.Sleep(d)
		case "exit":
			code, err := strconv.Atoi(value)
			if err != nil {
				fail("exit: %v", err)
			}
			os.Exit(code)
		case "run":
			argv := args[i+1:]
			if len(argv) == 0 {
				fail("run: no command")
			}
			var stdout, stderr bytes.Buffer
			cmd := exec.Command(argv[0], argv[1:]...)
			cmd.Stdout, cmd.Stderr = &stdout, &stderr
			res := runResult{Argv: argv}
			if err := cmd.Run(); err != nil {
				res.Exit = -1
				if exitErr, ok := err.(*exec.ExitError); ok {
					res.Exit = exitErr.ExitCode()
				} else {
					res.Stderr = err.Error()
				}
			}
			res.Stdout, res.Stderr = stdout.String(), res.Stderr+stderr.String()
			data, _ := json.Marshal(res)
			writeAtomic(value, data)
			return
		default:
			fail("unknown step %q", args[i])
		}
	}
}

func writeAtomic(path string, data []byte) {
	tmp, err := os.CreateTemp(filepath.Dir(path), ".fixture-*")
	if err != nil {
		fail("write %s: %v", path, err)
	}
	if _, err := tmp.Write(data); err != nil {
		fail("write %s: %v", path, err)
	}
	tmp.Close()
	if err := os.Rename(tmp.Name(), path); err != nil {
		fail("write %s: %v", path, err)
	}
}

func fail(format string, args ...any) {
	fmt.Fprintf(os.Stderr, "fixtureprog: "+format+"\n", args...)
	os.Exit(98)
}
