package core

import (
	"bufio"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"testing"
	"time"
)

func TestReserveNameIsFreedWhenItsProcessIsKilled(t *testing.T) {
	const helper = "MODALBOX_TEST_RESERVE"
	if name := os.Getenv(helper); name != "" {
		if _, err := ReserveName(name); err != nil {
			fmt.Println(err)
			return
		}
		fmt.Println("reserved")
		time.Sleep(time.Minute)
		return
	}
	t.Setenv("MODALBOX_DIR", t.TempDir())
	cmd := exec.Command(os.Args[0], "-test.run=^"+t.Name()+"$")
	cmd.Env = append(os.Environ(), helper+"=prep-x")
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	line, _ := bufio.NewReader(out).ReadString('\n')
	if line != "reserved\n" {
		t.Errorf("helper said %q", line)
	}
	if _, err := ReserveName("prep-x"); !errors.Is(err, ErrNameReserved) {
		t.Errorf("reserving a taken name: %v", err)
	}
	if release, err := ReserveName("prep-y"); err != nil {
		t.Errorf("reserving another name: %v", err)
	} else {
		release()
	}
	_ = cmd.Process.Kill()
	_ = cmd.Wait()
	release, err := ReserveName("prep-x")
	if err != nil {
		t.Fatalf("the killed process still has the name: %v", err)
	}
	if _, err := ReserveName("prep-x"); !errors.Is(err, ErrNameReserved) {
		t.Errorf("reserved twice in one process: %v", err)
	}
	release()
	release()
	if release, err = ReserveName("prep-x"); err != nil {
		t.Fatal(err)
	}
	release()
}
