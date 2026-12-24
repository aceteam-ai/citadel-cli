package heartbeat

import (
	"context"
	"strings"
	"testing"

	"github.com/aceteam-ai/citadel-cli/internal/declaredsession"
)

func TestHeartbeatCarriesDeclaredSessionsOnlyWhenPresent(t *testing.T) {
	var current *declaredsession.Report
	provider := func() *declaredsession.Report { return current }
	stub := &redisAPIStub{}
	api, _ := newTestAPIPublisher(t, stub)
	api.SetDeclaredSessionsProvider(provider)
	direct, mr, _ := newTestRedisPublisher(t)
	direct.SetDeclaredSessionsProvider(provider)
	for i, present := range []bool{false, true} {
		if present {
			current = &declaredsession.Report{Sessions: []declaredsession.SessionReport{{Name: "lane", State: "running"}}}
		}
		if err := api.publishStatus(context.Background()); err != nil {
			t.Fatal(err)
		}
		if err := direct.publishStatus(context.Background()); err != nil {
			t.Fatal(err)
		}
		landed := stub.landed()
		if got := landed[len(landed)-1].DeclaredSessions; (got != nil) != present || present && got.Sessions[0].Name != "lane" {
			t.Fatalf("API heartbeat: %+v", got)
		}
		if strings.Contains(streamEntries(t, mr)[i]["payload"], `"declared_sessions"`) != present {
			t.Fatal("Redis heartbeat does not match")
		}
	}
}
