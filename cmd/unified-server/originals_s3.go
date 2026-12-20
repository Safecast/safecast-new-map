package main

import (
	"bytes"
	"context"
	"flag"
	"io"
	"log"
	"path"
	"strings"
	"sync"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/s3"
)

// S3 clone of every original, next to where api.safecast.org keeps its imports
// (uploads/bgeigie_import/source/<import_id>/<file>). Simple Map uses string track
// IDs, so it gets its own prefix in the same bucket and cannot collide with the
// API's numeric IDs.
var (
	originalsS3Bucket = flag.String("originals-s3-bucket", "",
		"S3 bucket that also receives a copy of every original (empty = disabled)")
	originalsS3Prefix = flag.String("originals-s3-prefix", "uploads/simplemap/source",
		"S3 key prefix for original copies: <prefix>/<trackID>/<file>")
	originalsS3Region = flag.String("originals-s3-region", "us-west-2", "S3 bucket region")
)

var (
	s3Once   sync.Once
	s3Client *s3.Client
)

func originalS3Key(prefix, trackID, filename string) string {
	p := originalPath("", trackID, filename) // <xx>/<track>/<name>
	return path.Join(strings.Trim(prefix, "/"), path.Base(path.Dir(p)), path.Base(p))
}

// saveOriginalS3 uploads a copy; never overwrites (If-None-Match). Errors are logged only.
func saveOriginalS3(trackID, filename string, content []byte) {
	bucket := strings.TrimSpace(*originalsS3Bucket)
	if bucket == "" || len(content) == 0 {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	s3Once.Do(func() {
		cfg, err := config.LoadDefaultConfig(ctx, config.WithRegion(*originalsS3Region))
		if err != nil {
			log.Printf("[originals-s3] aws config: %v", err)
			return
		}
		s3Client = s3.NewFromConfig(cfg)
	})
	if s3Client == nil {
		return
	}
	key := originalS3Key(*originalsS3Prefix, trackID, filename)
	_, err := s3Client.PutObject(ctx, &s3.PutObjectInput{
		Bucket:      aws.String(bucket),
		Key:         aws.String(key),
		Body:        bytes.NewReader(content),
		IfNoneMatch: aws.String("*"),
	})
	if err != nil && !strings.Contains(err.Error(), "PreconditionFailed") {
		log.Printf("[originals-s3] track %s s3://%s/%s: %v", trackID, bucket, key, err)
	}
}

// loadOriginalS3 fetches an archived original; nil when S3 is disabled or the object is missing.
func loadOriginalS3(trackID, filename string) []byte {
	bucket := strings.TrimSpace(*originalsS3Bucket)
	if bucket == "" {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	s3Once.Do(func() {
		if cfg, err := config.LoadDefaultConfig(ctx, config.WithRegion(*originalsS3Region)); err == nil {
			s3Client = s3.NewFromConfig(cfg)
		}
	})
	if s3Client == nil {
		return nil
	}
	out, err := s3Client.GetObject(ctx, &s3.GetObjectInput{
		Bucket: aws.String(bucket), Key: aws.String(originalS3Key(*originalsS3Prefix, trackID, filename)),
	})
	if err != nil {
		return nil
	}
	defer out.Body.Close()
	b, err := io.ReadAll(io.LimitReader(out.Body, 64<<20))
	if err != nil {
		return nil
	}
	return b
}
