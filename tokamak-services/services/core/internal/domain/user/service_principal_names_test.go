package user

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"

	"tokamak/contract/serviceaccount"
)

type principalNamesRepo struct {
	Repository
	names map[uint]string
	err   error
}

func (repo *principalNamesRepo) RenameServicePrincipal(_ context.Context, id uint, name string) error {
	if repo.err != nil {
		return repo.err
	}
	repo.names[id] = name
	return nil
}

type principalNamesDirectory func(context.Context, uint) ([]serviceaccount.PrincipalName, error)

func (directory principalNamesDirectory) ServicePrincipalNames(ctx context.Context, after uint) ([]serviceaccount.PrincipalName, error) {
	return directory(ctx, after)
}

func TestRefreshServicePrincipalNames(t *testing.T) {
	repo := &principalNamesRepo{names: map[uint]string{1: "Agent sa_00000000000000000001", 101: "old-name"}}
	service := NewService(repo)
	service.AddPostUpsertHook(func(context.Context, *User) error {
		t.Fatal("name refresh must not provision a person")
		return nil
	})
	var cursors []uint
	directory := principalNamesDirectory(func(_ context.Context, after uint) ([]serviceaccount.PrincipalName, error) {
		cursors = append(cursors, after)
		if after == 100 {
			return []serviceaccount.PrincipalName{{UserID: 101, Name: "renamed-agent"}, {UserID: 102, Name: "invalid name"}}, nil
		}
		names := make([]serviceaccount.PrincipalName, serviceaccount.NamePageSize)
		for index := range names {
			names[index] = serviceaccount.PrincipalName{UserID: uint(index + 1), Name: fmt.Sprintf("agent-%03d", index+1)}
		}
		return names, nil
	})
	require.NoError(t, service.RefreshServicePrincipalNames(context.Background(), directory))
	require.Equal(t, []uint{0, 100}, cursors)
	require.Equal(t, "agent-001", repo.names[1])
	require.Equal(t, "renamed-agent", repo.names[101])
	require.NotContains(t, repo.names, uint(102))
}

func TestRefreshServicePrincipalNamesFailures(t *testing.T) {
	failure := errors.New("unavailable")
	for _, test := range []struct {
		name              string
		rows              []serviceaccount.PrincipalName
		readErr, writeErr error
	}{
		{name: "auth unavailable", readErr: failure},
		{name: "write failed", rows: []serviceaccount.PrincipalName{{UserID: 1, Name: "agent-one"}}, writeErr: failure},
		{name: "zero cursor", rows: []serviceaccount.PrincipalName{{Name: "agent-one"}}},
		{name: "repeated cursor", rows: []serviceaccount.PrincipalName{{UserID: 1, Name: "agent-one"}, {UserID: 1, Name: "agent-two"}}},
		{name: "oversized page", rows: make([]serviceaccount.PrincipalName, serviceaccount.NamePageSize+1)},
	} {
		t.Run(test.name, func(t *testing.T) {
			repo := &principalNamesRepo{names: map[uint]string{}, err: test.writeErr}
			directory := principalNamesDirectory(func(context.Context, uint) ([]serviceaccount.PrincipalName, error) { return test.rows, test.readErr })
			require.Error(t, NewService(repo).RefreshServicePrincipalNames(context.Background(), directory))
		})
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	require.ErrorIs(t, NewService(nil).RefreshServicePrincipalNames(ctx, nil), context.Canceled)
}
