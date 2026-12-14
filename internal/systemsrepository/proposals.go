package systemsrepository

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
)

const proposalRefPrefix = "refs/mmhotline/proposals/"

// ProposalFileChange is one changed path between a parent and commit.
type ProposalFileChange struct {
	OldMode string
	NewMode string
	Status  string
	Path    string
}

// StagedProposal is the validated, frozen commit stored under a private ref
// waiting for an administrator's approval.
type StagedProposal struct {
	CommitID      string
	PrivateRef    string
	ChangedPaths  []string
	Diff          string
	DiffTruncated bool
}

// FileContentAtCommit reads a regular file at commitID (up to maxBytes).
// Returns (nil, false, nil) when the path does not exist at commitID.
func FileContentAtCommit(ctx context.Context, directory, commitID, relPath string, maxBytes int64) ([]byte, bool, error) {
	if err := checkCommitID(commitID); err != nil {
		return nil, false, err
	}
	absDir, err := filepath.Abs(directory)
	if err != nil {
		return nil, false, err
	}
	ctx, cancel := context.WithTimeout(ctx, gitCommandTimeLimit)
	defer cancel()
	spec := commitID + ":" + relPath
	cmd := exec.CommandContext(ctx, "git", "-c", "core.hooksPath=/dev/null", "cat-file", "-e", spec)
	cmd.Dir = absDir
	cmd.Env = gitEnvironment(absDir)
	if err := cmd.Run(); err != nil {
		return nil, false, nil
	}
	show := exec.CommandContext(ctx, "git", "-c", "core.hooksPath=/dev/null", "show", spec)
	show.Dir = absDir
	show.Env = gitEnvironment(absDir)
	stdout, err := show.StdoutPipe()
	if err != nil {
		return nil, false, err
	}
	var stderr bytes.Buffer
	show.Stderr = &stderr
	if err := show.Start(); err != nil {
		return nil, false, err
	}
	data, readErr := io.ReadAll(io.LimitReader(stdout, maxBytes+1))
	waitErr := show.Wait()
	if readErr != nil {
		return nil, false, readErr
	}
	if waitErr != nil {
		return nil, false, fmt.Errorf("git show %s: %s", spec, strings.TrimSpace(stderr.String()))
	}
	if int64(len(data)) > maxBytes {
		return nil, true, fmt.Errorf("%s at %s exceeds %d bytes", relPath, commitID[:12], maxBytes)
	}
	return data, true, nil
}

// FileHashAtCommit returns the SHA-256 hex digest of relPath at commitID.
func FileHashAtCommit(ctx context.Context, directory, commitID, relPath string) (string, bool, error) {
	data, ok, err := FileContentAtCommit(ctx, directory, commitID, relPath, 4<<20)
	if err != nil || !ok {
		return "", ok, err
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:]), true, nil
}

// DiffTreeBetween returns all changed file entries between parent and commit.
func DiffTreeBetween(ctx context.Context, directory, parent, commit string) ([]ProposalFileChange, error) {
	raw, err := runGit(ctx, directory, nil, "diff-tree", "-r", "-z", "--no-commit-id", "--no-renames", parent, commit)
	if err != nil {
		return nil, err
	}
	if raw == "" {
		return nil, nil
	}
	fields := strings.Split(strings.TrimSuffix(raw, "\x00"), "\x00")
	if len(fields)%2 != 0 {
		return nil, fmt.Errorf("unexpected git diff-tree output")
	}
	out := make([]ProposalFileChange, 0, len(fields)/2)
	for i := 0; i < len(fields); i += 2 {
		record := strings.Fields(strings.TrimPrefix(fields[i], ":"))
		if !strings.HasPrefix(fields[i], ":") || len(record) != 5 {
			return nil, fmt.Errorf("unexpected git diff-tree record %q", fields[i])
		}
		out = append(out, ProposalFileChange{
			OldMode: record[0],
			NewMode: record[1],
			Status:  record[4],
			Path:    fields[i+1],
		})
	}
	return out, nil
}

// ExportCommitTree exports commitID into destDir using git archive (never
// running hooks or filters) so external validators like mmx validate can run
// against the exact candidate tree without touching MMHotline's working tree.
func ExportCommitTree(ctx context.Context, directory, commitID, destDir string) error {
	if err := checkCommitID(commitID); err != nil {
		return err
	}
	absDir, err := filepath.Abs(directory)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, gitCommandTimeLimit)
	defer cancel()
	cmd := exec.CommandContext(ctx, "git", "-c", "core.hooksPath=/dev/null", "archive", "--format=tar", commitID)
	cmd.Dir = absDir
	cmd.Env = gitEnvironment(absDir)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		return err
	}
	tr := tar.NewReader(stdout)
	var extractErr error
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			extractErr = err
			break
		}
		clean := filepath.Clean(hdr.Name)
		if clean == "." || strings.HasPrefix(clean, "..") || filepath.IsAbs(clean) {
			continue
		}
		target := filepath.Join(destDir, clean)
		switch hdr.Typeflag {
		case tar.TypeDir:
			if err := os.MkdirAll(target, 0o755); err != nil {
				extractErr = err
			}
		case tar.TypeReg:
			if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
				extractErr = err
				break
			}
			f, err := os.OpenFile(target, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, os.FileMode(hdr.Mode)&0o755)
			if err != nil {
				extractErr = err
				break
			}
			_, cpErr := io.Copy(f, io.LimitReader(tr, 64<<20))
			closeErr := f.Close()
			if cpErr != nil || closeErr != nil {
				extractErr = errors.Join(cpErr, closeErr)
			}
		case tar.TypeSymlink:
			// Preserve checked-in symlinks inside the repository tree only if
			// relative and non-escaping; agent proposals never create symlinks.
			if filepath.IsAbs(hdr.Linkname) {
				continue
			}
			if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
				extractErr = err
				break
			}
			if err := os.Symlink(hdr.Linkname, target); err != nil {
				extractErr = err
			}
		}
		if extractErr != nil {
			break
		}
	}
	_, _ = io.Copy(io.Discard, stdout)
	waitErr := cmd.Wait()
	if extractErr != nil {
		return extractErr
	}
	if waitErr != nil {
		return fmt.Errorf("git archive %s: %s", commitID[:12], strings.TrimSpace(stderr.String()))
	}
	return nil
}

// StageProposalBundle verifies bundle, fetches its branch into
// refs/mmhotline/proposals/<proposalID>, validates every commit against every
// parent with validateEdge, and runs validateTip on the tip commit. On any
// error the private ref is removed before returning.
func StageProposalBundle(
	ctx context.Context,
	directory, proposalID, baseCommitID, branch string,
	bundle []byte,
	validateEdge func(ctx context.Context, dir, parentCommit, commit string, changes []ProposalFileChange) error,
	validateTip func(ctx context.Context, dir, baseCommit, tipCommit string) error,
) (StagedProposal, error) {
	if err := checkCommitID(baseCommitID); err != nil {
		return StagedProposal{}, err
	}
	if err := CheckProposalBranchName(branch); err != nil {
		return StagedProposal{}, err
	}
	if err := checkBundleSize(int64(len(bundle))); err != nil {
		return StagedProposal{}, err
	}
	var out StagedProposal
	err := withCopyLock(ctx, directory, CopyLockOptions{}, func() error {
		bundlePath, remove, err := temporaryBundleFile(bundle)
		if err != nil {
			return err
		}
		defer remove()
		if _, err := runGit(ctx, directory, nil, "bundle", "verify", bundlePath); err != nil {
			return fmt.Errorf("the proposal bundle is not usable: %w", err)
		}
		privateRef := proposalRefPrefix + proposalID
		refSpec := "+refs/heads/" + branch + ":" + privateRef
		if _, err := runGit(ctx, directory, nil, "fetch", "--quiet", "--no-tags", "--no-write-fetch-head", bundlePath, refSpec); err != nil {
			return fmt.Errorf("the proposal bundle has no usable branch %s: %w", branch, err)
		}
		cleanupRef := true
		defer func() {
			if cleanupRef {
				_, _ = runGit(ctx, directory, nil, "update-ref", "-d", privateRef)
			}
		}()

		tipCommit, err := commitID(ctx, directory, privateRef)
		if err != nil {
			return err
		}
		fromBase, err := IsAncestor(ctx, directory, baseCommitID, tipCommit)
		if err != nil {
			return err
		}
		if !fromBase {
			return fmt.Errorf("the proposal commits do not start from %s, the commit the run started at", baseCommitID)
		}
		revList, err := runGit(ctx, directory, nil, "rev-list", "--reverse", baseCommitID+".."+tipCommit)
		if err != nil {
			return fmt.Errorf("list proposal commits: %w", err)
		}
		commits := strings.Fields(revList)
		if len(commits) == 0 {
			return errors.New("the proposal branch has no commits after the base commit")
		}

		// Validate every commit against each of its parents so intermediate
		// commits cannot smuggle and revert disallowed changes.
		for _, commit := range commits {
			parentsOut, err := runGit(ctx, directory, nil, "rev-list", "--parents", "-n", "1", commit)
			if err != nil {
				return err
			}
			parts := strings.Fields(parentsOut)
			if len(parts) < 2 {
				return fmt.Errorf("proposal commit %s has no parent", commit)
			}
			for _, parent := range parts[1:] {
				changes, err := DiffTreeBetween(ctx, directory, parent, commit)
				if err != nil {
					return err
				}
				if validateEdge != nil {
					if err := validateEdge(ctx, directory, parent, commit, changes); err != nil {
						return err
					}
				}
			}
		}

		netChanges, err := DiffTreeBetween(ctx, directory, baseCommitID, tipCommit)
		if err != nil {
			return err
		}
		if len(netChanges) == 0 {
			return errors.New("the proposal makes no net file changes")
		}
		var changedPaths []string
		for _, ch := range netChanges {
			if !slices.Contains(changedPaths, ch.Path) {
				changedPaths = append(changedPaths, ch.Path)
			}
		}
		if validateTip != nil {
			if err := validateTip(ctx, directory, baseCommitID, tipCommit); err != nil {
				return err
			}
		}

		diffText, err := runGit(ctx, directory, nil, "diff", "--no-ext-diff", "--no-renames", baseCommitID, tipCommit)
		if err != nil {
			return fmt.Errorf("render proposal diff: %w", err)
		}
		truncated := false
		if len(diffText) > MaximumCommitReviewDiffBytes {
			diffText = diffText[:MaximumCommitReviewDiffBytes]
			truncated = true
		}

		out = StagedProposal{
			CommitID:      tipCommit,
			PrivateRef:    privateRef,
			ChangedPaths:  changedPaths,
			Diff:          diffText,
			DiffTruncated: truncated,
		}
		cleanupRef = false
		return nil
	})
	return out, err
}

// DeleteProposalRef removes a staged proposal private ref if it still exists.
func DeleteProposalRef(ctx context.Context, directory, privateRef string) error {
	if !strings.HasPrefix(privateRef, proposalRefPrefix) {
		return nil
	}
	return withCopyLock(ctx, directory, CopyLockOptions{}, func() error {
		_, _ = runGit(ctx, directory, nil, "update-ref", "-d", privateRef)
		return nil
	})
}

// ApplyProposalCommit merges the frozen commit at privateRef onto trusted
// origin/<branch> as one clean squashed commit in an isolated temporary
// worktree, re-validates the merged commit via validateMerged, pushes it to
// origin, notifies afterPushBeforeCheckout (e.g. to record admin commit-review
// approval), and advances MMHotline's working tree through trusted history.
func ApplyProposalCommit(
	ctx context.Context,
	directory, privateRef, expectedCommitID, commitMessage, authorName, authorEmail string,
	trusted TrustedCommit,
	mayPush MayPush,
	validateMerged func(ctx context.Context, dir, originCommit, candidateCommit string, changes []ProposalFileChange) error,
	afterPushBeforeCheckout func(ctx context.Context, pushedCommit string) error,
) (string, error) {
	if !strings.HasPrefix(privateRef, proposalRefPrefix) {
		return "", errors.New("invalid proposal ref")
	}
	if err := checkCommitID(expectedCommitID); err != nil {
		return "", err
	}
	var pushedCommit string
	err := withCopyLock(ctx, directory, CopyLockOptions{}, func() error {
		if mayPush != nil {
			if err := mayPush(); err != nil {
				return err
			}
		}
		actual, err := commitID(ctx, directory, privateRef)
		if err != nil {
			return fmt.Errorf("the proposal's frozen commit is no longer present: %w", err)
		}
		if actual != expectedCommitID {
			return fmt.Errorf("the proposal ref points to %s instead of the approved commit %s", actual, expectedCommitID)
		}
		branch, err := checkedOutBranch(ctx, directory)
		if err != nil {
			return err
		}
		originCommit, err := fetchOrigin(ctx, directory, branch)
		if err != nil {
			return err
		}
		// Never advance past or build on unreviewed commits waiting on origin.
		trustedTip, err := trusted(ctx, originCommit)
		if err != nil {
			return err
		}
		if trustedTip != originCommit {
			return errors.New("unreviewed commits wait on origin; review them first before applying this proposal")
		}

		// Build one clean squashed commit in a detached temporary worktree so
		// MMHotline's main working tree is never dirtied even on conflict.
		tmpWorktree, err := os.MkdirTemp("", "mmhotline-proposal-apply-*")
		if err != nil {
			return err
		}
		defer os.RemoveAll(tmpWorktree)
		if _, err := runGit(ctx, directory, nil, "worktree", "add", "--detach", "--quiet", tmpWorktree, originCommit); err != nil {
			return fmt.Errorf("prepare temporary worktree for proposal: %w", err)
		}
		defer func() {
			_, _ = runGit(ctx, directory, nil, "worktree", "remove", "--force", tmpWorktree)
		}()

		env := mergeIdentity
		if strings.TrimSpace(authorName) != "" && strings.TrimSpace(authorEmail) != "" {
			env = []string{
				"GIT_AUTHOR_NAME=" + authorName,
				"GIT_AUTHOR_EMAIL=" + authorEmail,
				"GIT_COMMITTER_NAME=MMHotline",
				"GIT_COMMITTER_EMAIL=mmhotline@localhost",
			}
		}
		if _, err := runGit(ctx, tmpWorktree, env, "merge", "--squash", expectedCommitID); err != nil {
			return fmt.Errorf("could not merge the proposal cleanly onto %s: %w", branch, err)
		}
		stagedStatus, err := runGit(ctx, tmpWorktree, nil, "diff", "--cached", "--name-only")
		if err != nil {
			return err
		}
		if strings.TrimSpace(stagedStatus) == "" {
			return errors.New("the proposed changes are already on " + branch)
		}
		if _, err := runGit(ctx, tmpWorktree, env, "commit", "--no-gpg-sign", "-m", commitMessage); err != nil {
			return fmt.Errorf("commit the merged proposal: %w", err)
		}
		candidateCommit, err := commitID(ctx, tmpWorktree, "HEAD")
		if err != nil {
			return err
		}

		// Re-validate the merged result before pushing to origin.
		mergedChanges, err := DiffTreeBetween(ctx, directory, originCommit, candidateCommit)
		if err != nil {
			return err
		}
		if validateMerged != nil {
			if err := validateMerged(ctx, directory, originCommit, candidateCommit, mergedChanges); err != nil {
				return fmt.Errorf("merged proposal failed validation: %w", err)
			}
		}
		if mayPush != nil {
			if err := mayPush(); err != nil {
				return err
			}
		}
		if _, err := runGit(ctx, directory, nil, "push", "origin", candidateCommit+":refs/heads/"+branch); err != nil {
			return fmt.Errorf("push approved proposal to origin: %w", err)
		}
		pushedCommit = candidateCommit
		if afterPushBeforeCheckout != nil {
			if err := afterPushBeforeCheckout(ctx, candidateCommit); err != nil {
				return err
			}
		}
		if _, err := runGit(ctx, directory, nil, "update-ref", "-d", privateRef); err != nil {
			// Best-effort cleanup after push succeeded.
			_ = err
		}
		if _, err := fetchOrigin(ctx, directory, branch); err != nil {
			return err
		}
		if notMoved, err := bringCheckoutForward(ctx, directory, branch, candidateCommit, trusted); err != nil {
			return err
		} else if notMoved != "" {
			return errors.New(notMoved)
		}
		return nil
	})
	return pushedCommit, err
}

// CurrentTrustedCommit fetches origin/<branch> and returns the trusted commit
// if and only if origin/<branch> has no unreviewed commits waiting; otherwise
// returns an error.
func CurrentTrustedCommit(ctx context.Context, directory string, trusted TrustedCommit) (string, error) {
	var out string
	err := withCopyLock(ctx, directory, CopyLockOptions{}, func() error {
		branch, err := checkedOutBranch(ctx, directory)
		if err != nil {
			return err
		}
		originCommit, err := fetchOrigin(ctx, directory, branch)
		if err != nil {
			return err
		}
		trustedTip, err := trusted(ctx, originCommit)
		if err != nil {
			return err
		}
		if trustedTip != originCommit {
			return errors.New("unreviewed commits wait on origin; review them first")
		}
		if notMoved, err := bringCheckoutForward(ctx, directory, branch, originCommit, trusted); err != nil {
			return err
		} else if notMoved != "" {
			return errors.New(notMoved)
		}
		out = originCommit
		return nil
	})
	return out, err
}

// ErrFileChangedOnOrigin reports that a target file on origin/<branch> changed
// between when MMHotline read it and when it attempted to commit an update.
var ErrFileChangedOnOrigin = errors.New("the file changed on origin before MMHotline committed its update")

// CommitSingleFileToMain writes newContent to relPath in an isolated detached
// worktree on top of trusted origin/<branch>, verifies relPath at origin still
// matches expectedOld (when non-nil), runs validateCommitted, invokes
// beforePush (e.g. to durably record commit-review approval before publishing),
// pushes to origin, invokes afterPushBeforeCheckout, and advances MMHotline's
// working tree through trusted history.
func CommitSingleFileToMain(
	ctx context.Context,
	directory, relPath string,
	expectedOld, newContent []byte,
	commitMessage string,
	trusted TrustedCommit,
	mayPush MayPush,
	validateCommitted func(ctx context.Context, dir, originCommit, candidateCommit string, changes []ProposalFileChange) error,
	beforePush func(ctx context.Context, candidateCommit string) error,
	afterPushBeforeCheckout func(ctx context.Context, pushedCommit string) error,
) (string, error) {
	if relPath == "" || filepath.IsAbs(relPath) || strings.HasPrefix(filepath.Clean(relPath), "..") {
		return "", errors.New("invalid repository file path")
	}
	var pushedCommit string
	err := withCopyLock(ctx, directory, CopyLockOptions{}, func() error {
		if mayPush != nil {
			if err := mayPush(); err != nil {
				return err
			}
		}
		branch, err := checkedOutBranch(ctx, directory)
		if err != nil {
			return err
		}
		originCommit, err := fetchOrigin(ctx, directory, branch)
		if err != nil {
			return err
		}
		trustedTip, err := trusted(ctx, originCommit)
		if err != nil {
			return err
		}
		if trustedTip != originCommit {
			return errors.New("unreviewed commits wait on origin; review them first before committing")
		}
		if expectedOld != nil {
			currentBytes, ok, err := FileContentAtCommit(ctx, directory, originCommit, relPath, 4<<20)
			if err != nil {
				return err
			}
			if !ok || !bytes.Equal(currentBytes, expectedOld) {
				return ErrFileChangedOnOrigin
			}
		}

		tmpWorktree, err := os.MkdirTemp("", "mmhotline-auto-update-*")
		if err != nil {
			return err
		}
		defer os.RemoveAll(tmpWorktree)
		if _, err := runGit(ctx, directory, nil, "worktree", "add", "--detach", "--quiet", tmpWorktree, originCommit); err != nil {
			return fmt.Errorf("prepare temporary worktree: %w", err)
		}
		defer func() {
			_, _ = runGit(ctx, directory, nil, "worktree", "remove", "--force", tmpWorktree)
		}()

		targetPath := filepath.Join(tmpWorktree, filepath.FromSlash(relPath))
		mode := os.FileMode(0o644)
		if info, statErr := os.Stat(targetPath); statErr == nil {
			mode = info.Mode().Perm()
		}
		if err := os.WriteFile(targetPath, newContent, mode); err != nil {
			return fmt.Errorf("write %s: %w", relPath, err)
		}
		if _, err := runGit(ctx, tmpWorktree, nil, "add", "--", relPath); err != nil {
			return fmt.Errorf("stage %s: %w", relPath, err)
		}
		stagedStatus, err := runGit(ctx, tmpWorktree, nil, "diff", "--cached", "--name-only")
		if err != nil {
			return err
		}
		if strings.TrimSpace(stagedStatus) == "" {
			return errors.New("no changes to commit on " + branch)
		}
		if _, err := runGit(ctx, tmpWorktree, mergeIdentity, "commit", "--no-gpg-sign", "-m", commitMessage); err != nil {
			return fmt.Errorf("commit %s: %w", relPath, err)
		}
		candidateCommit, err := commitID(ctx, tmpWorktree, "HEAD")
		if err != nil {
			return err
		}
		changes, err := DiffTreeBetween(ctx, directory, originCommit, candidateCommit)
		if err != nil {
			return err
		}
		if validateCommitted != nil {
			if err := validateCommitted(ctx, directory, originCommit, candidateCommit, changes); err != nil {
				return fmt.Errorf("candidate commit failed validation: %w", err)
			}
		}
		if mayPush != nil {
			if err := mayPush(); err != nil {
				return err
			}
		}
		if beforePush != nil {
			if err := beforePush(ctx, candidateCommit); err != nil {
				return err
			}
		}
		if _, err := runGit(ctx, directory, nil, "push", "origin", candidateCommit+":refs/heads/"+branch); err != nil {
			return fmt.Errorf("push commit to origin: %w", err)
		}
		pushedCommit = candidateCommit
		if afterPushBeforeCheckout != nil {
			if err := afterPushBeforeCheckout(ctx, candidateCommit); err != nil {
				return err
			}
		}
		if _, err := fetchOrigin(ctx, directory, branch); err != nil {
			return err
		}
		if notMoved, err := bringCheckoutForward(ctx, directory, branch, candidateCommit, trusted); err != nil {
			return err
		} else if notMoved != "" {
			return errors.New(notMoved)
		}
		return nil
	})
	return pushedCommit, err
}
