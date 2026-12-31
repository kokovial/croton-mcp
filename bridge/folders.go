package bridge

import (
	"context"
	"slices"
)

// Folder is one bounded mailbox result. Name originates from the configured
// local Bridge and is returned only after a successful LIST completion.
type Folder struct {
	Name      string
	Delimiter string
}

// MailboxStatus contains safe, read-only mailbox counters.
type MailboxStatus struct {
	Messages    int
	UIDNext     uint32
	UIDValidity uint32
	Unseen      int
}

// FolderCount is one listed mailbox with the counters its own STATUS read.
type FolderCount struct {
	Folder Folder
	Status MailboxStatus
}

// ListFolders returns at most the configured folder limit. The adapter never
// exposes IMAP LIST options or a caller-controlled wire pattern.
func (adapter *Adapter) ListFolders(ctx context.Context) ([]Folder, error) {
	var folders []Folder
	err := adapter.execute(ctx, "list_folders", func(operationContext context.Context, worker *bridgeWorker) error {
		result, err := adapter.listFolders(operationContext, worker)
		if err != nil {
			return err
		}

		folders = result
		return nil
	})
	if err != nil {
		return nil, err
	}

	return folders, nil
}

// FolderCounts returns, in request order, the mailboxes the bounded LIST
// names exactly mailboxes, only INBOX matching case-insensitively, each with
// the counters one STATUS reads on the session that listed them. Every name is
// resolved before the first STATUS, and a name the complete listing lacks is
// CodeMailboxNotFound. Any failure fails the whole selection; a replay repeats
// every command.
func (adapter *Adapter) FolderCounts(ctx context.Context, mailboxes ...string) ([]FolderCount, error) {
	for _, mailbox := range mailboxes {
		if mailbox == "" {
			return nil, errorCode(CodeMailboxNotFound)
		}
		if len(mailbox) > maxMailboxNameBytes {
			return nil, errorCode(CodeBoundsExceeded)
		}
	}

	var counts []FolderCount
	err := adapter.execute(ctx, "list_folders", func(operationContext context.Context, worker *bridgeWorker) error {
		folders, err := adapter.listFolders(operationContext, worker)
		if err != nil {
			return err
		}
		result := make([]FolderCount, len(mailboxes))
		for position, mailbox := range mailboxes {
			index := slices.IndexFunc(folders, func(listed Folder) bool { return mailboxIdentityMatches(mailbox, listed.Name) })
			if index < 0 {
				return errorCode(CodeMailboxNotFound)
			}
			result[position].Folder = folders[index]
		}
		for position := range result {
			if result[position].Status, err = worker.session.Status(operationContext, result[position].Folder.Name); err != nil {
				return err
			}
		}

		counts = result
		return nil
	})
	if err != nil {
		return nil, err
	}

	return counts, nil
}

func (adapter *Adapter) listFolders(ctx context.Context, worker *bridgeWorker) ([]Folder, error) {
	folders, err := worker.session.List(ctx, adapter.config.Bounds.MaxFolderResults)
	if err != nil {
		return nil, err
	}
	if len(folders) > adapter.config.Bounds.MaxFolderResults {
		return nil, errorCode(CodeBoundsExceeded)
	}

	return folders, nil
}

// Status returns selected counters without changing the selected mailbox.
func (adapter *Adapter) Status(ctx context.Context, mailbox string) (MailboxStatus, error) {
	if mailbox == "" {
		return MailboxStatus{}, errorCode(CodeMailboxNotFound)
	}
	if len(mailbox) > maxMailboxNameBytes {
		return MailboxStatus{}, errorCode(CodeBoundsExceeded)
	}

	var status MailboxStatus
	err := adapter.execute(ctx, "status", func(operationContext context.Context, worker *bridgeWorker) error {
		result, err := worker.session.Status(operationContext, mailbox)
		if err != nil {
			return err
		}

		status = result
		return nil
	})
	if err != nil {
		return MailboxStatus{}, err
	}

	return status, nil
}
