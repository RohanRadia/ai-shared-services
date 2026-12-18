package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/example-org/ai-context-layer/internal/attach"
	"github.com/example-org/ai-context-layer/internal/attachgcs"
)

// cmdAttachStage implements `context attach-stage --file=PATH [--inline] [--bucket=NAME]`.
// Run with the owner's own ADC/gcloud user credentials (Route A: no runtime SA
// can write or delete objects in the staging bucket). Touches no database,
// never logs file content, and prints ONE JSON line matching attach.Part for
// use with draft_email.
//
// Feature flag: ATTACHMENTS_ENABLED defaults to true (the owner override t312u).
// Setting ATTACHMENTS_ENABLED=false (or any explicit non-true value) refuses with
// policy_blocked and exits non-zero.
func cmdAttachStage(ctx context.Context, args []string) error {
	return runAttachStage(ctx, args, os.Getenv, os.Stdout, nil)
}

func attachmentsFlagEnabled(getenv func(string) string) bool {
	v := strings.ToLower(strings.TrimSpace(getenv("ATTACHMENTS_ENABLED")))
	if v == "" {
		return true // the owner override t312u: default ON; false acts as emergency off-switch
	}
	return v == "true" || v == "1" || v == "yes" || v == "on"
}

func runAttachStage(ctx context.Context, args []string, getenv func(string) string, out io.Writer, up *attachgcs.Uploader) error {
	fs := flag.NewFlagSet("attach-stage", flag.ContinueOnError)
	filePath := fs.String("file", "", "path to the local file to stage (regular file, <= 5 MiB)")
	inline := fs.Bool("inline", false, "stage as an inline image (JPEG, PNG, GIF, or WebP)")
	bucket := fs.String("bucket", "", "private GCS staging bucket name (or ATTACH_STAGING_BUCKET)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if !attachmentsFlagEnabled(getenv) {
		return fmt.Errorf("%w: attachments disabled by ATTACHMENTS_ENABLED", attach.ErrPolicyBlocked)
	}
	if strings.TrimSpace(*filePath) == "" {
		return errors.New("invalid_argument: --file is required")
	}
	bkt := strings.TrimSpace(*bucket)
	if bkt == "" {
		bkt = strings.TrimSpace(getenv("ATTACH_STAGING_BUCKET"))
	}
	if bkt == "" {
		return errors.New("invalid_argument: --bucket or ATTACH_STAGING_BUCKET is required")
	}
	uploader := up
	if uploader == nil {
		uploader = &attachgcs.Uploader{Bucket: bkt}
	} else if uploader.Bucket == "" {
		cp := *uploader
		cp.Bucket = bkt
		uploader = &cp
	}
	part, err := uploader.StageFile(ctx, *filePath, *inline)
	if err != nil {
		if errors.Is(err, attach.ErrPolicyBlocked) {
			return fmt.Errorf("%w", attach.ErrPolicyBlocked)
		}
		return err
	}
	line, err := json.Marshal(part)
	if err != nil {
		return err
	}
	_, err = fmt.Fprintf(out, "%s\n", line)
	return err
}
