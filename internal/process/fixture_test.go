package process

import (
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// The test binary doubles as the child process fixture:
//
//	process.test xq-fixture MODE [ARG]
//
// Modes:
//
//	output     three stdout lines and one stderr line, exit 0
//	silent     no output, exit 0
//	fail       one line, exit 3
//	tree       a child and grandchild in the group, then sleep
//	sleep      sleep until signalled
//	stubborn   ignore SIGINT and SIGTERM, then sleep
//	graceful   exit 0 on SIGINT
//	leftover   leave a background child in the group, exit 0
//	daemon     start a child in a new session, exit 0
//	daemon-wait start a child in a new session, then sleep
//	flood N    write N numbered lines
//	env        print the working directory and environment
func TestMain(m *testing.M) {
	if len(os.Args) > 2 && os.Args[1] == "xq-fixture" {
		os.Exit(runFixture(os.Args[2], os.Args[3:]))
	}
	os.Exit(m.Run())
}

func fixtureArgv(mode string, args ...string) []string {
	exe, err := os.Executable()
	if err != nil {
		panic(err)
	}
	return append([]string{exe, "xq-fixture", mode}, args...)
}

func spawnFixture(mode string, session bool) int {
	argv := fixtureArgv(mode)
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: session}
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr // Descendants share the log pipe.
	if err := cmd.Start(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(90)
	}
	return cmd.Process.Pid
}

func runFixture(mode string, args []string) int {
	switch mode {
	case "output":
		for i := 1; i <= 3; i++ {
			fmt.Printf("out-%d\n", i)
		}
		fmt.Fprintln(os.Stderr, "err-1")
	case "silent":
	case "fail":
		fmt.Println("failing")
		return 3
	case "tree":
		fmt.Printf("pid %d\n", spawnFixture("subtree", false))
		time.Sleep(time.Hour)
	case "subtree":
		fmt.Printf("pid %d\n", spawnFixture("sleep", false))
		time.Sleep(time.Hour)
	case "sleep":
		fmt.Println("ready")
		time.Sleep(time.Hour)
	case "stubborn":
		signal.Ignore(syscall.SIGINT, syscall.SIGTERM)
		fmt.Println("ready")
		time.Sleep(time.Hour)
	case "graceful":
		ch := make(chan os.Signal, 1)
		signal.Notify(ch, syscall.SIGINT)
		fmt.Println("ready")
		<-ch
		fmt.Println("interrupted")
		return 0
	case "leftover":
		fmt.Printf("pid %d\n", spawnFixture("sleep", false))
	case "daemon":
		fmt.Printf("pid %d\n", spawnFixture("sleep", true))
	case "daemon-wait":
		fmt.Printf("pid %d\n", spawnFixture("sleep", true))
		time.Sleep(time.Hour)
	case "flood":
		n, _ := strconv.Atoi(args[0])
		for i := 1; i <= n; i++ {
			fmt.Printf("line %07d %s\n", i, strings.Repeat("x", 40))
		}
	case "env":
		wd, _ := os.Getwd()
		fmt.Println("cwd=" + wd)
		for _, kv := range os.Environ() {
			fmt.Println("env:" + kv)
		}
	default:
		fmt.Fprintln(os.Stderr, "unknown fixture", mode)
		return 99
	}
	return 0
}
