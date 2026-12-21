package compose

import (
	"bytes"
	"context"
	"fmt"
	"os/exec"
	"slices"
	"strings"

	"github.com/mbroadhead/holt/internal/registry"
)

// CloneDatabases pipes pg_dump in from's postgres container into psql in
// to's. The two servers are separate, so CREATE DATABASE ... TEMPLATE cannot
// reach across them. A database to already has is skipped, and one whose
// copy fails is dropped, so rerunning finishes the job.
func (Driver) CloneDatabases(ctx context.Context, from, to *registry.Instance) ([]string, error) {
	src, err := container(ctx, from, "postgres")
	if err != nil {
		return nil, err
	}
	dst, err := container(ctx, to, "postgres")
	if err != nil {
		return nil, err
	}
	const list = "select datname from pg_database where not datistemplate and datname <> 'postgres' order by 1"
	have, err := psqlLines(ctx, src, list)
	if err != nil {
		return nil, err
	}
	present, err := psqlLines(ctx, dst, list)
	if err != nil {
		return nil, err
	}
	var copied []string
	for _, db := range have {
		if slices.Contains(present, db) {
			continue
		}
		if err := cloneOne(ctx, src, dst, db); err != nil {
			psqlLines(ctx, dst, fmt.Sprintf(`drop database if exists "%s"`, db))
			return copied, fmt.Errorf("copying %s from %s: %w", db, from.Name, err)
		}
		copied = append(copied, db)
	}
	return copied, nil
}

func cloneOne(ctx context.Context, src, dst, db string) error {
	if _, err := psqlLines(ctx, dst, fmt.Sprintf(`create database "%s"`, db)); err != nil {
		return err
	}
	dump := exec.CommandContext(ctx, "docker", "exec", src, "pg_dump", "-U", "postgres", "--no-owner", "--no-privileges", db)
	load := exec.CommandContext(ctx, "docker", "exec", "-i", dst, "psql", "-U", "postgres", "-q", "-v", "ON_ERROR_STOP=1", "-d", db)
	pipe, err := dump.StdoutPipe()
	if err != nil {
		return err
	}
	var dumpErr, loadErr bytes.Buffer
	dump.Stderr, load.Stdin, load.Stderr, load.Stdout = &dumpErr, pipe, &loadErr, &bytes.Buffer{}
	if err := dump.Start(); err != nil {
		return err
	}
	if err := load.Run(); err != nil {
		dump.Process.Kill()
		dump.Wait()
		return fmt.Errorf("psql: %v: %s", err, strings.TrimSpace(loadErr.String()))
	}
	if err := dump.Wait(); err != nil {
		return fmt.Errorf("pg_dump: %v: %s", err, strings.TrimSpace(dumpErr.String()))
	}
	return nil
}

func (Driver) SQL(ctx context.Context, inst *registry.Instance, service, sql string) ([]string, error) {
	ctr, err := container(ctx, inst, service)
	if err != nil {
		return nil, err
	}
	return psqlLines(ctx, ctr, sql)
}

// container is the running container of an instance's service.
func container(ctx context.Context, inst *registry.Instance, service string) (string, error) {
	out, err := exec.CommandContext(ctx, "docker", "ps", "-q",
		"--filter", "label=com.docker.compose.project="+Project(inst),
		"--filter", "label=com.docker.compose.service="+service).Output()
	if err != nil {
		return "", fmt.Errorf("docker ps: %w", dockerErr(err))
	}
	ids := strings.Fields(string(out))
	if len(ids) == 0 {
		return "", fmt.Errorf("%s has no running %s: run holt up in %s", inst.Name, service, inst.Root)
	}
	return ids[0], nil
}

func psqlLines(ctx context.Context, ctr, sql string) ([]string, error) {
	out, err := exec.CommandContext(ctx, "docker", "exec", ctr, "psql", "-U", "postgres", "-tAc", sql).CombinedOutput()
	if err != nil {
		return nil, fmt.Errorf("psql: %v: %s", err, strings.TrimSpace(string(out)))
	}
	return strings.Fields(string(out)), nil
}
