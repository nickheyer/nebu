// Package safetensors reads shard headers and config files.
package safetensors

import (
	"context"
	"fmt"
	"path"

	"github.com/lotekrelay/nebu/pkg/formats"
	v1 "github.com/lotekrelay/nebu/pkg/proto/nebu/v1"
	"github.com/lotekrelay/nebu/pkg/text"
	"golang.org/x/sync/errgroup"
)

const (
	maxConfig    = 16 << 20
	shardReaders = 8
)

func (f Format) Read(ctx context.Context, open formats.Opener, group *formats.Group) (*v1.RawModel, error) {
	raw := &v1.RawModel{FormatId: group.FormatID, Group: group.Name, Metadata: map[string]string{}}
	// A checkpoint of many shards is read several at a time, the tensors kept in shard order
	shards := make([]*v1.RawModel, len(group.Weights))
	eg, gctx := errgroup.WithContext(ctx)
	eg.SetLimit(shardReaders)
	for i, a := range group.Weights {
		eg.Go(func() error {
			part := &v1.RawModel{Metadata: map[string]string{}}
			if err := readShard(gctx, open, a, part); err != nil {
				return fmt.Errorf("%s: %w", a.GetPath(), err)
			}
			shards[i] = part
			return nil
		})
	}
	if err := eg.Wait(); err != nil {
		return nil, err
	}
	for _, part := range shards {
		raw.Tensors = append(raw.Tensors, part.Tensors...)
		for k, v := range part.Metadata {
			raw.Metadata[k] = v
		}
	}
	// Read auxiliary configs first and config.json last so authoritative model config keys are never clobbered.
	configs := group.Files[v1.ArtifactRole_ARTIFACT_ROLE_CONFIG]
	var primary []*v1.Artifact
	for _, a := range configs {
		if path.Base(a.GetPath()) == "config.json" {
			primary = append(primary, a)
			continue
		}
		if err := readConfig(ctx, open, a, raw.Metadata); err != nil {
			return nil, err
		}
	}
	for _, a := range primary {
		if err := readConfig(ctx, open, a, raw.Metadata); err != nil {
			return nil, err
		}
	}
	return raw, nil
}

func readConfig(ctx context.Context, open formats.Opener, a *v1.Artifact, into map[string]string) error {
	data, err := formats.ReadAll(ctx, open, a, maxConfig)
	if err == nil {
		err = text.FlattenJSON(data, "", into)
	}
	if err != nil {
		return fmt.Errorf("%s: %w", a.GetPath(), err)
	}
	return nil
}

func readShard(ctx context.Context, open formats.Opener, a *v1.Artifact, raw *v1.RawModel) error {
	blob, err := open(ctx, a)
	if err != nil {
		return err
	}
	defer blob.Close()
	metadata, tensors, err := formats.SafetensorsHeader(blob, blob.Size())
	if err != nil {
		return err
	}
	for k, v := range metadata {
		raw.Metadata[k] = v
	}
	raw.Tensors = append(raw.Tensors, tensors...)
	return nil
}
