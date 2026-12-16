//go:build unit

package service

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

type updateServiceCacheStub struct {
	data string
}

func (s *updateServiceCacheStub) GetUpdateInfo(context.Context) (string, error) {
	if s.data == "" {
		return "", errors.New("cache miss")
	}
	return s.data, nil
}

func (s *updateServiceCacheStub) SetUpdateInfo(_ context.Context, data string, _ time.Duration) error {
	s.data = data
	return nil
}

type updateServiceGitHubClientStub struct {
	release        *GitHubRelease
	recentReleases []*GitHubRelease
	recentErr      error
}

func (s *updateServiceGitHubClientStub) FetchLatestRelease(context.Context, string) (*GitHubRelease, error) {
	return s.release, nil
}

func (s *updateServiceGitHubClientStub) FetchRecentReleases(context.Context, string, int) ([]*GitHubRelease, error) {
	return s.recentReleases, s.recentErr
}

func (s *updateServiceGitHubClientStub) DownloadFile(context.Context, string, string, int64) error {
	panic("DownloadFile should not be called when no update is available")
}

func (s *updateServiceGitHubClientStub) FetchChecksumFile(context.Context, string) ([]byte, error) {
	panic("FetchChecksumFile should not be called when no update is available")
}

func TestUpdateServicePerformUpdateNoUpdateReturnsSentinel(t *testing.T) {
	svc := NewUpdateService(
		&updateServiceCacheStub{},
		&updateServiceGitHubClientStub{
			release: &GitHubRelease{
				TagName: "v0.1.132",
				Name:    "v0.1.132",
			},
		},
		"0.1.132",
		"release",
	)

	err := svc.PerformUpdate(context.Background())

	require.Error(t, err)
	require.True(t, errors.Is(err, ErrNoUpdateAvailable))
	require.ErrorIs(t, err, ErrNoUpdateAvailable)
}

func newRollbackTestService(current string, releases []*GitHubRelease) *UpdateService {
	return NewUpdateService(
		&updateServiceCacheStub{},
		&updateServiceGitHubClientStub{recentReleases: releases},
		current,
		"release",
	)
}

func TestUpdateServiceListRollbackVersionsFiltersAndCaps(t *testing.T) {
	releases := []*GitHubRelease{
		{TagName: "v0.1.148-schedule.1", PublishedAt: "2026-07-09T00:00:00Z"},            // newer than current: excluded
		{TagName: "v0.1.147-schedule.1", PublishedAt: "2026-07-08T00:00:00Z"},            // current: excluded
		{TagName: "v0.1.146-rc1", PublishedAt: "2026-07-07T12:00:00Z", Prerelease: true}, // prerelease: excluded
		{TagName: "v0.1.146-schedule.1", PublishedAt: "2026-07-07T00:00:00Z"},
		{TagName: "v0.1.145-schedule.1", PublishedAt: "2026-07-06T00:00:00Z", Draft: true}, // draft: excluded
		{TagName: "v0.1.144-schedule.1", PublishedAt: "2026-07-05T00:00:00Z"},
		{TagName: "v0.1.144-schedule.1", PublishedAt: "2026-07-05T00:00:00Z"}, // duplicate: excluded
		{TagName: "v0.1.143-schedule.1", PublishedAt: "2026-07-04T00:00:00Z"},
		{TagName: "v0.1.142-schedule.1", PublishedAt: "2026-07-03T00:00:00Z"}, // beyond cap of 3: excluded
	}
	svc := newRollbackTestService("0.1.147-schedule.1", releases)

	versions, err := svc.ListRollbackVersions(context.Background())

	require.NoError(t, err)
	require.Len(t, versions, 3)
	require.Equal(t, "0.1.146-schedule.1", versions[0].Version)
	require.Equal(t, "0.1.144-schedule.1", versions[1].Version)
	require.Equal(t, "0.1.143-schedule.1", versions[2].Version)
}

func TestUpdateServiceListRollbackVersionsSortsUnorderedInput(t *testing.T) {
	releases := []*GitHubRelease{
		{TagName: "v0.1.144-schedule.1"},
		{TagName: "v0.1.146-schedule.1"},
		{TagName: "v0.1.145-schedule.1"},
	}
	svc := newRollbackTestService("0.1.147-schedule.1", releases)

	versions, err := svc.ListRollbackVersions(context.Background())

	require.NoError(t, err)
	require.Len(t, versions, 3)
	require.Equal(t, "0.1.146-schedule.1", versions[0].Version)
	require.Equal(t, "0.1.145-schedule.1", versions[1].Version)
	require.Equal(t, "0.1.144-schedule.1", versions[2].Version)
}

func TestUpdateServiceListRollbackVersionsEmptyWhenNoneOlder(t *testing.T) {
	releases := []*GitHubRelease{
		{TagName: "v0.1.147-schedule.1"},
		{TagName: "v0.1.148-schedule.1"},
	}
	svc := newRollbackTestService("0.1.147-schedule.1", releases)

	versions, err := svc.ListRollbackVersions(context.Background())

	require.NoError(t, err)
	require.Empty(t, versions)
}

func TestUpdateServiceListRollbackVersionsPropagatesFetchError(t *testing.T) {
	svc := NewUpdateService(
		&updateServiceCacheStub{},
		&updateServiceGitHubClientStub{recentErr: errors.New("github unavailable")},
		"0.1.147-schedule.1",
		"release",
	)

	_, err := svc.ListRollbackVersions(context.Background())

	require.Error(t, err)
	require.Contains(t, err.Error(), "github unavailable")
}

func TestUpdateServiceRollbackToVersionRejectsDisallowedTargets(t *testing.T) {
	releases := []*GitHubRelease{
		{TagName: "v0.1.148-schedule.1"},
		{TagName: "v0.1.147-schedule.1"},
		{TagName: "v0.1.146-schedule.1"},
		{TagName: "v0.1.145-schedule.1"},
		{TagName: "v0.1.144-schedule.1"},
		{TagName: "v0.1.143-schedule.1"},
		{TagName: "v0.1.142-schedule.1"},
	}
	svc := newRollbackTestService("0.1.147-schedule.1", releases)

	for _, target := range []string{
		"",                    // empty
		"0.1.147-schedule.1",  // current version
		"v0.1.147-schedule.1", // current version with prefix
		"0.1.148-schedule.1",  // newer than current
		"0.1.142-schedule.1",  // older than the 3 most recent
		"9.9.9-schedule.1",    // nonexistent
	} {
		err := svc.RollbackToVersion(context.Background(), target)
		require.ErrorIs(t, err, ErrRollbackVersionNotAllowed, "target %q should be rejected", target)
	}
}

func TestUpdateServiceRollbackToVersionAcceptsVPrefix(t *testing.T) {
	// No platform asset in the release: the target passes the allowlist check
	// and fails later at asset lookup, proving the version itself was accepted.
	releases := []*GitHubRelease{
		{TagName: "v0.1.147-schedule.1"},
		{TagName: "v0.1.146-schedule.1"},
	}
	svc := newRollbackTestService("0.1.147-schedule.1", releases)

	err := svc.RollbackToVersion(context.Background(), "v0.1.146-schedule.1")

	require.Error(t, err)
	require.NotErrorIs(t, err, ErrRollbackVersionNotAllowed)
	require.Contains(t, err.Error(), "no compatible release found")
}

func TestCompareVersionsCustomRevision(t *testing.T) {
	ordered := []string{"0.2.28-schedule.9", "0.2.29", "0.2.29-schedule.1", "0.2.29-schedule.2", "0.2.29-schedule.10", "0.2.30", "0.2.30-schedule.1"}
	for i := range ordered {
		for j := range ordered {
			require.Equal(t, cmp.Compare(i, j), compareVersions(ordered[i], "v"+ordered[j]), "%s vs %s", ordered[i], ordered[j])
		}
	}
}

func TestUpdateServiceDetectsNewCustomRevision(t *testing.T) {
	svc := NewUpdateService(&updateServiceCacheStub{}, &updateServiceGitHubClientStub{
		release: &GitHubRelease{TagName: "v0.2.29-schedule.3"},
	}, "0.2.29-schedule.2", "release")

	info, err := svc.CheckUpdate(context.Background(), true)

	require.NoError(t, err)
	require.True(t, info.HasUpdate)
	require.Equal(t, "0.2.29-schedule.3", info.LatestVersion)
}

func TestUpdateServiceIgnoresCacheFromOtherSource(t *testing.T) {
	cache := &updateServiceCacheStub{data: fmt.Sprintf(`{"latest":"9.9.9","timestamp":%d}`, time.Now().Unix())}
	svc := NewUpdateService(cache, &updateServiceGitHubClientStub{
		release: &GitHubRelease{TagName: "v0.2.29-schedule.2"},
	}, "0.2.29-schedule.2", "release")

	info, err := svc.CheckUpdate(context.Background(), false)
	require.NoError(t, err)
	require.False(t, info.Cached)
	require.False(t, info.HasUpdate)

	info, err = svc.CheckUpdate(context.Background(), false)
	require.NoError(t, err)
	require.True(t, info.Cached)
}

func TestUpdateServiceRollbackSkipsNonCustomReleases(t *testing.T) {
	svc := newRollbackTestService("0.2.29-schedule.3", []*GitHubRelease{
		{TagName: "v0.2.29-schedule.2"},
		{TagName: "v0.2.29-schedule.1", Prerelease: true},
		{TagName: "v0.2.20"},
	})

	versions, err := svc.ListRollbackVersions(context.Background())

	require.NoError(t, err)
	require.Len(t, versions, 1)
	require.Equal(t, "0.2.29-schedule.2", versions[0].Version)
	require.ErrorIs(t, svc.RollbackToVersion(context.Background(), "0.2.20"), ErrRollbackVersionNotAllowed)
}
