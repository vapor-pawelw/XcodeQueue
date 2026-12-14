package store

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"syscall"
	"time"

	"xcodequeue/internal/model"
	"xcodequeue/internal/ports"
)

var _ ports.JobLabelSource = (*Store)(nil)

// Older workers reject unknown fields in state.json. Keep labels separate
// so they can finish and accept work while a newer client submits titles.
// Bound each rewrite and avoid one open per row in large history views.
const (
	jobsPerLabelPage = 256
	maxLabelPageSize = 1 << 20 // Enough for 256 fully JSON-escaped labels.
)

type labelRecord struct {
	ID         string    `json:"id"`
	AdmittedAt time.Time `json:"admitted_at"`
	model.JobLabels
}

type labelPage map[uint64]labelRecord

func labelPageNumber(sequence uint64) uint64 {
	return (sequence-1)/jobsPerLabelPage + 1
}

func (s *Store) labelPath(page uint64) string {
	return filepath.Join(s.dir, fmt.Sprintf("job-labels-%d.json", page))
}

func readLabelPage(path string) (labelPage, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Size() > maxLabelPageSize || info.Mode().Perm()&0077 != 0 ||
		info.Sys().(*syscall.Stat_t).Nlink != 1 || info.Sys().(*syscall.Stat_t).Uid != uint32(os.Geteuid()) {
		return nil, errors.New("expected a private job label file")
	}
	data, err := io.ReadAll(io.LimitReader(f, maxLabelPageSize+1))
	if err != nil {
		return nil, err
	}
	var page labelPage
	if len(data) > maxLabelPageSize || json.Unmarshal(data, &page) != nil || page == nil || len(page) > jobsPerLabelPage {
		return nil, errors.New("invalid job label file")
	}
	return page, nil
}

// JobLabelReader is used by a single status or wait report in ascending
// admission order. Missing or unreadable decoration never hides queue state.
func (s *Store) JobLabelReader() func(*model.Job) model.JobLabels {
	var page labelPage
	var current uint64
	return func(job *model.Job) model.JobLabels {
		number := labelPageNumber(job.Sequence)
		if number != current {
			page, _ = readLabelPage(s.labelPath(number))
			current = number
		}
		r, ok := page[job.Sequence]
		if !ok || r.ID != job.ID || !r.AdmittedAt.Equal(job.AdmittedAt) || r.JobLabels.Validate() != nil {
			return model.JobLabels{}
		}
		return r.JobLabels
	}
}

// Only called for new admissions under state.lock. Publish the labels
// first, so a visible job has its labels even if the submitting CLI exits.
// A crash before publishing state can leave a record for an unused sequence.
// The ID and timestamp check prevents it from decorating a later admission.
func (s *Store) saveJobLabels(job *model.Job) error {
	if job.Request.Labels == (model.JobLabels{}) {
		return nil
	}
	path := s.labelPath(labelPageNumber(job.Sequence))
	page, err := readLabelPage(path)
	if err != nil {
		return err
	}
	if page == nil {
		page = make(labelPage)
	}
	page[job.Sequence] = labelRecord{ID: job.ID, AdmittedAt: job.AdmittedAt, JobLabels: job.Request.Labels}
	data, err := json.Marshal(page)
	if err != nil {
		return err
	}
	if len(data) > maxLabelPageSize || len(page) > jobsPerLabelPage {
		return errors.New("job label file is too large")
	}
	return s.replaceFile(path, data, nil)
}
