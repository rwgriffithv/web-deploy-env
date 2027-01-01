package storage

import (
	"os"
	"path/filepath"
	"testing"
)

func TestParseMountInfoExtractsNFSMountAndEscapes(t *testing.T) {
	path := filepath.Join(t.TempDir(), "mountinfo")
	content := "" +
		"36 35 98:0 /srv/media /var/lib/media\\040space rw,relatime shared:1 - nfs4 node-c:/srv/media rw,vers=4.1,hard,timeo=600,retrans=2,actimeo=0,lookupcache=none\n" +
		"99 35 0:1 / / rw,relatime shared:2 - ext4 /dev/root rw\n" +
		"malformed line without separator\n"
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatalf("write mountinfo: %v", err)
	}
	records, err := parseMountInfo(path)
	if err != nil {
		t.Fatalf("parseMountInfo: %v", err)
	}
	if len(records) != 2 {
		t.Fatalf("expected 2 records, got %d: %+v", len(records), records)
	}
	nfs := records[0]
	if nfs.mountPoint != "/var/lib/media space" || nfs.fsType != "nfs4" {
		t.Fatalf("unexpected first record: %+v", nfs)
	}
	for _, option := range []string{"hard", "timeo=600", "retrans=2", "actimeo=0", "lookupcache=none", "vers=4.1"} {
		if !nfs.options[option] {
			t.Fatalf("parsed options missing %q: %+v", option, nfs.options)
		}
	}
	if records[1].mountPoint != "/" || records[1].fsType != "ext4" {
		t.Fatalf("unexpected second record: %+v", records[1])
	}
}

func TestVerifyNFSOptionsFailsClosed(t *testing.T) {
	base := func() map[string]bool {
		return map[string]bool{
			"hard":             true,
			"timeo=600":        true,
			"retrans=2":        true,
			"actimeo=0":        true,
			"lookupcache=none": true,
		}
	}
	for _, versionOption := range []string{"nfsvers=4.1", "vers=4.1", "minorversion=1"} {
		options := base()
		options[versionOption] = true
		if err := verifyNFSOptions("/var/lib/media", "nfs4", options); err != nil {
			t.Fatalf("valid NFS options with %s rejected: %v", versionOption, err)
		}
		if err := verifyNFSOptions("/var/lib/media", "nfs", options); err != nil {
			t.Fatalf("valid nfs options with %s rejected: %v", versionOption, err)
		}
	}
	if err := verifyNFSOptions("/var/lib/media", "ext4", map[string]bool{}); err != nil {
		t.Fatalf("non-NFS filesystem must not require NFS options: %v", err)
	}

	for _, missing := range []string{"hard", "timeo=600", "retrans=2", "actimeo=0", "lookupcache=none"} {
		options := base()
		options["vers=4.1"] = true
		delete(options, missing)
		if err := verifyNFSOptions("/var/lib/media", "nfs4", options); err == nil {
			t.Fatalf("missing %q was accepted", missing)
		}
	}

	soft := base()
	soft["vers=4.1"] = true
	soft["soft"] = true
	if err := verifyNFSOptions("/var/lib/media", "nfs4", soft); err == nil {
		t.Fatal("soft NFS mount was accepted")
	}

	wrongVersion := base()
	wrongVersion["vers=4.0"] = true
	if err := verifyNFSOptions("/var/lib/media", "nfs4", wrongVersion); err == nil {
		t.Fatal("NFSv4.0 mount was accepted")
	}
}

func TestMountInfoForCurrentPathReturnsAEntry(t *testing.T) {
	if _, err := os.Stat("/proc/self/mountinfo"); err != nil {
		t.Skip("/proc/self/mountinfo unavailable")
	}
	dir := t.TempDir()
	fsType, _, err := mountInfoFor(dir)
	if err != nil {
		t.Fatalf("mountInfoFor(%s): %v", dir, err)
	}
	if fsType == "" {
		t.Fatalf("mountInfoFor(%s) returned empty filesystem type", dir)
	}
}
