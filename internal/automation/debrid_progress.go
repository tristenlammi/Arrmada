package automation

import "context"

// FileProgress hears a file-by-file TorBox run (Delete (Locally), a TorBox pick) move on:
// done of total files are finished, so file done+1 is the one being worked on now (done
// == total: all of them are). It only reports; it never changes what the run does.
type FileProgress func(done, total int)

type fileProgressKey struct{}

// WithFileProgress makes the file-by-file runs under ctx report to fn. The job that runs
// them turns it into its progress bar and "File 41 of 327".
func WithFileProgress(ctx context.Context, fn FileProgress) context.Context {
	if fn == nil {
		return ctx
	}
	return context.WithValue(ctx, fileProgressKey{}, fn)
}

// reportFiles tells ctx's FileProgress, if any, that done of total files are finished.
func reportFiles(ctx context.Context, done, total int) {
	if fn, ok := ctx.Value(fileProgressKey{}).(FileProgress); ok && total > 0 {
		fn(min(done, total), total)
	}
}
