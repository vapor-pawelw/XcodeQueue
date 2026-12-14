//go:build !darwin

package process

import (
	"context"
	"os"
	"time"
)

const platformSupported = false

func readProc(int) (procInfo, error)           { return procInfo{}, errUnsupported }
func listGroup(int) ([]procInfo, error)        { return nil, errUnsupported }
func listSession(int) ([]procInfo, error)      { return nil, errUnsupported }
func listUser(int) ([]procInfo, error)         { return nil, errUnsupported }
func listAll() ([]procInfo, error)             { return nil, errUnsupported }
func argMax() (int, error)                     { return 0, errUnsupported }
func processEnv(int, []byte) ([]string, error) { return nil, errUnsupported }
func waitExit(int) error                       { return errUnsupported }
func processCwd(int) (string, error)           { return "", errUnsupported }
func processSession(int) (int, error)          { return 0, errUnsupported }

func fileBirth(info os.FileInfo) time.Time { return info.ModTime() }

func waitForHelperExits(context.Context, []procInfo) error { return errUnsupported }

func (*Supervisor) checkBazel(context.Context, clientCompletion) error {
	return errUnsupported
}

func (*handle) captureBazelLocation()                {}
func (*handle) saveBazelLocation()                   {}
func (*handle) recordBazelUse(scanResult, time.Time) {}
