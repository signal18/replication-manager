// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2021 SIGNAL18 CLOUD SAS
// License: GNU General Public License, version 3. Redistribution/Reuse of this code is permitted under the GNU v3 license, as an additional term ALL code must carry the original Author(s) credit in comment form.
// See LICENSE in this directory for the integral text.

package server

import (
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"

	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/utils/meethelper"
	"github.com/signal18/replication-manager/utils/state"
)

// meetAuthRequiredKey is the support state of a chat login that GitLab holds on a page only the
// person (or a GitLab admin) can answer: its OAuth consent page or its sign-in page.
const meetAuthRequiredKey = "GWARN028"

// meetAuthMax bounds the accounts tracked (F4): one per GitLab account that logs in to the chat.
const meetAuthMax = 64

// meetAuthState holds, per GitLab account, why its last support chat login was held by GitLab. A
// login of that account that gets its meet token clears it; a login that fails for another
// reason (a timeout) leaves it as it is: it proves nothing about the consent.
type meetAuthState struct {
	mu    sync.Mutex
	users map[string]string // account -> the plain message of meethelper.MeetAuthRequiredError
}

// track records the result of one meet login of user.
func (m *meetAuthState) track(user string, err error) {
	var authErr *meethelper.MeetAuthRequiredError
	held := errors.As(err, &authErr)
	m.mu.Lock()
	defer m.mu.Unlock()
	if err == nil {
		delete(m.users, user)
		return
	}
	if !held {
		return
	}
	if m.users == nil {
		m.users = make(map[string]string)
	}
	if _, ok := m.users[user]; !ok && len(m.users) >= meetAuthMax {
		for k := range m.users { // drop one: the bound is a safety net, not a policy
			delete(m.users, k)
			break
		}
	}
	m.users[user] = authErr.Error()
}

// snapshot copies the recorded accounts and messages.
func (m *meetAuthState) snapshot() map[string]string {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make(map[string]string, len(m.users))
	for user, msg := range m.users {
		out[user] = msg
	}
	return out
}

// produceMeetAuthStates opens GWARN028 while a chat login waits on a person: one state, one
// sentence per account (usually one).
func (repman *ReplicationManager) produceMeetAuthStates() {
	users := repman.meetAuthRequired.snapshot()
	if len(users) == 0 {
		return
	}
	msgs := make([]string, 0, len(users))
	for _, msg := range users {
		msgs = append(msgs, msg)
	}
	sort.Strings(msgs)
	repman.SetState(meetAuthRequiredKey, state.State{
		ErrType: "WARNING",
		ErrKey:  meetAuthRequiredKey,
		ErrDesc: fmt.Sprintf(config.GlobalError[meetAuthRequiredKey], strings.Join(msgs, " | ")),
		ErrFrom: "REPMAN",
	})
}
