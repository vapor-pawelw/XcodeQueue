package cleanup

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"xcodequeue/internal/fileid"
	"xcodequeue/internal/model"
)

// Each slot has a separate receipt in private queue state. Nothing written
// inside a build output alone can register it. The empty witness disappears
// with the directory, so a reused directory inode cannot authorize cleanup.
const slotWitness = ".xq-cleanup-owner"

type slotOwner struct {
	Version    int                `json:"version"`
	Repository string             `json:"repository"`
	Slot       string             `json:"slot"`
	Directory  model.FileIdentity `json:"directory"`
	Witness    model.FileIdentity `json:"witness"`
}

func receiptName(slot string) string { return "cleanup-" + slot + ".json" }

// PrepareSlotOutput runs under the worker's slot lease. Existing directories
// remain usable, but only a successful mkdir authorizes a new registration.
func PrepareSlotOutput(reg model.Registration, index int) error {
	if reg.Builder.Mode != model.BuilderDedicated || index < 0 || index >= model.PoolSize {
		return errors.New("expected a dedicated builder pool slot")
	}
	state, err := openState(reg)
	if err != nil {
		return err
	}
	defer state.Close()
	if err := state.Mkdir(outputRoot, 0700); err != nil && !errors.Is(err, fs.ErrExist) {
		return err
	}
	root, err := openDirectory(state, outputRoot)
	if err != nil {
		return fmt.Errorf("slot output root: %w", err)
	}
	defer root.Close()
	name := model.SlotID(index)
	err = root.Mkdir(name, 0700)
	created := err == nil
	if !created && !errors.Is(err, fs.ErrExist) {
		return err
	}
	slot, err := openDirectory(root, name)
	if err != nil {
		return fmt.Errorf("slot output path %q: %w", reg.SlotOutputDir(index), err)
	}
	defer slot.Close()
	if !created {
		return nil
	}

	// Never overwrite an unknown file or link at the receipt path. A crash
	// before publication leaves the directory unregistered on the next run.
	if _, err := readOwner(state, reg.Repository.ID, name); err != nil {
		return err
	}
	contents, err := fs.ReadDir(slot.FS(), ".")
	if err != nil {
		return err
	}
	if len(contents) != 0 {
		return fmt.Errorf("slot output %q changed during creation; refusing to register it", slot.Name())
	}
	dirInfo, err := slot.Stat(".")
	if err != nil {
		return err
	}
	dirID, err := fileid.Of(dirInfo)
	if err != nil {
		return err
	}
	witness, err := slot.OpenFile(slotWitness, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	info, err := witness.Stat()
	if err := errors.Join(err, witness.Close()); err != nil {
		return err
	}
	witnessID, err := fileid.Of(info)
	if err != nil {
		return err
	}
	owner := slotOwner{Version: 1, Repository: reg.Repository.ID, Slot: name, Directory: dirID, Witness: witnessID}
	return owner.publish(state)
}

func (owner slotOwner) publish(state *os.Root) error {
	name := receiptName(owner.Slot)
	tmp := name + "." + rand.Text()
	file, err := state.OpenFile(tmp, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	defer state.Remove(tmp)
	err = json.NewEncoder(file).Encode(owner)
	if err == nil {
		err = file.Sync()
	}
	if err := errors.Join(err, file.Close()); err != nil {
		return err
	}
	return state.Rename(tmp, name)
}

func readOwner(state *os.Root, repoID, slot string) (*slotOwner, error) {
	name := receiptName(slot)
	owner, err := readInventory[slotOwner](state, name)
	if err != nil {
		return nil, fmt.Errorf("read %q: %w", name, err)
	}
	if owner == nil {
		return nil, nil
	}
	if owner.Version != 1 || owner.Repository != repoID ||
		owner.Slot != slot || owner.Directory.Inode == 0 || owner.Witness.Inode == 0 {
		return nil, fmt.Errorf("invalid slot ownership record %q", name)
	}
	return owner, nil
}

func (owner slotOwner) matches(root *os.Root, info fs.FileInfo) (bool, error) {
	id, err := fileid.Of(info)
	if err != nil || !info.IsDir() || id != owner.Directory {
		return false, err
	}
	slot, err := openDirectory(root, owner.Slot)
	if err != nil {
		return false, err
	}
	defer slot.Close()
	witness, err := slot.Lstat(slotWitness)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return owner.matchesWitness(witness)
}

func (owner slotOwner) matchesWitness(witness fs.FileInfo) (bool, error) {
	if !witness.Mode().IsRegular() || witness.Size() != 0 {
		return false, nil
	}
	witnessID, err := fileid.Of(witness)
	return witnessID == owner.Witness, err
}

func (owner slotOwner) verifyWitness(dir *os.Root, name string) error {
	info, err := dir.Lstat(name)
	if err != nil {
		return err
	}
	ok, err := owner.matchesWitness(info)
	if err != nil {
		return err
	}
	if !ok {
		return errors.New("slot ownership changed during cleanup")
	}
	return nil
}

// Link the witness into the parent before touching any outputs. This both
// checks that the parent is writable and keeps the original marker available
// for a no-clobber restore if the final rmdir fails.
func removeSlot(ctx context.Context, root *os.Root, target candidate) (err error) {
	slot, err := openDirectory(root, target.Name)
	if err != nil {
		return err
	}
	if err := verifyOpenedDirectory(slot, target.info); err != nil {
		return err
	}
	defer slot.Close()
	saved := slotWitness + "." + rand.Text()
	if err := root.Link(filepath.Join(target.Name, slotWitness), saved); err != nil {
		return fmt.Errorf("preserve slot ownership for retry: %w", err)
	}
	if err := target.Owner.verifyWitness(root, saved); err != nil {
		return err
	}
	defer func() {
		// Do not unlink a replacement at the temporary name.
		removeErr := target.Owner.verifyWitness(root, saved)
		if removeErr == nil {
			removeErr = root.Remove(saved)
		}
		err = errors.Join(err, removeErr)
	}()
	children, err := fs.ReadDir(slot.FS(), ".")
	if err != nil {
		return err
	}
	for _, child := range children {
		if err := ctx.Err(); err != nil {
			return err
		}
		if strings.EqualFold(child.Name(), slotWitness) {
			continue
		}
		if strings.EqualFold(child.Name(), ".git") {
			return errors.New("slot now contains Git metadata")
		}
		if err := slot.RemoveAll(child.Name()); err != nil {
			return err
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := target.Owner.verifyWitness(slot, slotWitness); err != nil {
		return err
	}
	if err := target.Owner.verifyWitness(root, saved); err != nil {
		return err
	}
	if err := verifySlotDirectory(root, target); err != nil {
		return err
	}
	if err := slot.Remove(slotWitness); err != nil {
		return err
	}
	return finishSlotRemoval(root, target, saved)
}

func verifySlotDirectory(root *os.Root, target candidate) error {
	info, err := root.Lstat(target.Name)
	if err != nil {
		return err
	}
	if !info.IsDir() || !os.SameFile(target.info, info) {
		return errors.New("slot directory changed during cleanup")
	}
	return nil
}

func finishSlotRemoval(root *os.Root, target candidate, saved string) error {
	if err := verifySlotDirectory(root, target); err != nil {
		return err
	}
	if err := root.Remove(target.Name); err != nil {
		// Never attach a marker to a replacement or overwrite an unexpected
		// file. Even on a retry the original directory and inode must match.
		if changed := verifySlotDirectory(root, target); changed != nil {
			return errors.Join(err, changed)
		}
		if changed := target.Owner.verifyWitness(root, saved); changed != nil {
			return errors.Join(err, changed)
		}
		restore := root.Link(saved, filepath.Join(target.Name, slotWitness))
		return errors.Join(err, restore)
	}
	return nil
}
