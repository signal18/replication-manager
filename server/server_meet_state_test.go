// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2021 SIGNAL18 CLOUD SAS
// License: GNU General Public License, version 3.

package server

import (
	"errors"
	"fmt"
	"testing"

	"github.com/signal18/replication-manager/utils/meethelper"
)

// A chat login GitLab holds on its consent page opens GWARN026 naming the account, and the next
// login of that account that gets its token closes it.
func TestMeetAuthRequiredState(t *testing.T) {
	repman := &ReplicationManager{}
	repman.InitAlertStateMachine()
	held := fmt.Errorf("error while getting MeetToken: %w",
		&meethelper.MeetAuthRequiredError{User: "ops@example.com", Reason: meethelper.MeetAuthConsent})
	repman.meetAuthRequired.track("ops@example.com", held)
	repman.meetAuthRequired.track("other@example.com", errors.New("timeout"))
	repman.produceMeetAuthStates()

	found := 0
	for key, st := range repman.StateMachine.GetLastOpenedStates() {
		if key != meetAuthRequiredKey {
			continue
		}
		if st.ErrKey == meetAuthRequiredKey {
			found++
			want := "support chat: GitLab asks to authorize Meet for ops@example.com; an admin can mark the Meet application trusted in GitLab"
			if st.ErrDesc != want {
				t.Fatalf("desc %q, want %q", st.ErrDesc, want)
			}
		}
	}
	if found != 1 {
		t.Fatalf("%d GWARN026 states, want 1", found)
	}

	repman.meetAuthRequired.track("ops@example.com", nil)
	if got := repman.meetAuthRequired.snapshot(); len(got) != 0 {
		t.Fatalf("after a login that got its token: %v, want none", got)
	}
}

// A failure for another reason keeps the account held; the tracked accounts stay bounded (F4).
func TestMeetAuthRequiredStateKeptAndBounded(t *testing.T) {
	var m meetAuthState
	held := &meethelper.MeetAuthRequiredError{User: "a", Reason: meethelper.MeetAuthSignIn}
	m.track("a", held)
	m.track("a", errors.New("timeout while getting MeetToken"))
	if _, ok := m.snapshot()["a"]; !ok {
		t.Fatalf("a timeout proves nothing about the consent: a must stay held")
	}
	for i := 0; i < 2*meetAuthMax; i++ {
		m.track(fmt.Sprintf("u%d", i), held)
	}
	if n := len(m.snapshot()); n > meetAuthMax {
		t.Fatalf("%d accounts tracked, bound %d", n, meetAuthMax)
	}
}
