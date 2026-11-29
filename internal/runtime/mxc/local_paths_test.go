package mxc

import "testing"

func TestNetworkMountTable(t *testing.T) {
	table := "1 0 0:1 / / rw - ext4 /dev/a rw\n" +
		"2 1 0:2 / /work/remote\\040share rw - nfs4 host:/path rw\n" +
		"3 1 0:3 / /other rw - cifs //server/share rw\n"
	for _, test := range []struct {
		path        string
		descendants bool
		reject      bool
	}{
		{"/work", true, true},
		{"/work", false, false},
		{"/work/remote share/file", false, true},
		{"/work/local", true, false},
		{"/other/file", false, true},
	} {
		if err := mountinfoLocal(table, test.path, test.descendants); (err != nil) != test.reject {
			t.Errorf("%s descendants=%v: %v", test.path, test.descendants, err)
		}
	}
	if mountinfoLocal("bad", "/work", false) == nil {
		t.Fatal("accepted invalid mount table")
	}
}
