package agent

import "testing"

func TestMountinfoHasFilesystemRoot(t *testing.T) {
	tests := []struct {
		name   string
		data   string
		target string
		want   bool
	}{
		{
			name:   "real root filesystem",
			data:   "0 0 0:1 / / rw - tmpfs tmpfs rw\n36 25 8:0 / /mnt/target rw - ext4 /dev/test rw\n",
			target: "/mnt/target", want: true,
		},
		{
			name:   "host subdirectory bind",
			data:   "0 0 0:1 / / rw - tmpfs tmpfs rw\n36 25 0:1 /etc /mnt/target rw - tmpfs tmpfs rw\n",
			target: "/mnt/target", want: false,
		},
		{
			name:   "host root bind",
			data:   "0 0 0:1 / / rw - tmpfs tmpfs rw\n36 25 0:1 / /mnt/target rw - tmpfs tmpfs rw\n",
			target: "/mnt/target", want: false,
		},
		{
			name:   "escaped mountpoint",
			data:   "0 0 0:1 / / rw - tmpfs tmpfs rw\n36 25 8:0 / /mnt/my\\040target rw - ext4 /dev/test rw\n",
			target: "/mnt/my target", want: true,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if got := mountinfoHasFilesystemRoot([]byte(test.data), test.target); got != test.want {
				t.Fatalf("mountinfoHasFilesystemRoot() = %v, want %v", got, test.want)
			}
		})
	}
}
