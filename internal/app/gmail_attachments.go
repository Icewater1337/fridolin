package app

import (
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"sync"

	"github.com/Icewater1337/fridolin/internal/fsx"
	"github.com/Icewater1337/fridolin/internal/httpapi"
)

// mailInbox saves Gmail attachments into a brain's media inbox, with the
// mail's provenance in NAME.mail.json beside each, and keeps the record of
// what it took in the brain's state in the data folder, which the brain
// cannot write: it outlives the file being filed, moved or deleted, so a
// scheduled agent never takes the same attachment twice.
type mailInbox struct{ b *App }

// mailTakenMu serialises the taken records' read-modify-write.
var mailTakenMu sync.Mutex

const mailTakenFile = "gmail-taken.json"

func (m mailInbox) Take(brain string, f httpapi.MailFile) (string, bool, error) {
	cfg := m.b.cfgs.Get()
	record := filepath.Join(brainStateOf(AbsPath(cfg.DataDir), brain).dir, mailTakenFile)
	key := f.Message + ":" + f.SHA256
	mailTakenMu.Lock()
	defer mailTakenMu.Unlock()
	taken := map[string]string{}
	switch data, err := os.ReadFile(record); {
	case errors.Is(err, fs.ErrNotExist):
	case err != nil:
		return "", false, err
	default:
		if err := json.Unmarshal(data, &taken); err != nil {
			return "", false, err
		}
	}
	if p, ok := taken[key]; ok {
		return p, true, nil
	}
	media := AbsPath(cfg.MediaDir)
	if media == "" {
		media = filepath.Join(AbsPath(cfg.DataDir), "media")
	}
	in := mediaInboxAt(media)
	dir := filepath.Join("gmail", f.Message)
	p, err := in.WriteNew(brain, dir, f.Name, f.Data)
	if err != nil {
		return "", false, err
	}
	if _, err := in.Write(brain, filepath.Join(dir, filepath.Base(p)+".mail.json"), f.Meta); err != nil {
		return "", false, err
	}
	taken[key] = p
	data, _ := json.MarshalIndent(taken, "", "  ")
	if err := os.MkdirAll(filepath.Dir(record), 0o700); err != nil {
		return "", false, err
	}
	return p, false, fsx.WriteFileAtomic(record, data, 0o600, false)
}
