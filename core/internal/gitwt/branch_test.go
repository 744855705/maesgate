package gitwt

import "testing"

func TestTaskBranchName(t *testing.T) {
	cases := []struct {
		integration string
		task        string
		want        string
	}{
		{integration: "maesgate/G001", task: "maesgate/G001/G001-T01", want: "maesgate/G001--G001-T01"},
		{integration: "maesgate/G001", task: "maesgate/G001/G001-T01/retry", want: "maesgate/G001--G001-T01--retry"},
		{integration: "maesgate/G001/", task: "maesgate/G001/G001-T01", want: "maesgate/G001--G001-T01"},
		{integration: "maesgate/G001", task: "maesgate/G001", want: "maesgate/G001--task"},
		{integration: "maesgate/G001", task: "maesgate-tasks/G001-T01", want: "maesgate-tasks/G001-T01"},
		{integration: "maesgate/G001", task: "maesgate/G001X/G001-T01", want: "maesgate/G001X/G001-T01"},
		{integration: "maesgate/G001", task: "maesgate/G002/G002-T01", want: "maesgate/G002/G002-T01"},
	}
	for _, tc := range cases {
		if got := taskBranchName(tc.integration, tc.task); got != tc.want {
			t.Errorf("taskBranchName(%q, %q) = %q, want %q", tc.integration, tc.task, got, tc.want)
		}
	}
}
