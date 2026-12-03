package provider

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/hashicorp/terraform-plugin-testing/helper/resource"
	"github.com/hashicorp/terraform-plugin-testing/knownvalue"
	"github.com/hashicorp/terraform-plugin-testing/plancheck"
	"github.com/hashicorp/terraform-plugin-testing/statecheck"
	"github.com/hashicorp/terraform-plugin-testing/tfjsonpath"
)

// fakePorkbun is just enough of the DNS API to drive the record resource
// offline. Like the real API, an edit whose "name" is empty or missing puts
// the record on the apex.
type fakePorkbun struct {
	mu      sync.Mutex
	nextID  int
	records map[string]map[string]string // id -> fields
	edits   []map[string]any             // every edit body, for assertions
}

func newFakePorkbun(t *testing.T) *httptest.Server {
	f := &fakePorkbun{nextID: 1000, records: map[string]map[string]string{}}
	srv := httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(srv.Close)
	return srv
}

func (f *fakePorkbun) serve(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()

	var body map[string]any
	_ = json.NewDecoder(r.Body).Decode(&body)
	str := func(k string) string { s, _ := body[k].(string); return s }

	i := strings.Index(r.URL.Path, "/v3/dns/")
	if i < 0 {
		http.NotFound(w, r)
		return
	}
	parts := strings.Split(r.URL.Path[i+len("/v3/dns/"):], "/")
	op, domain := parts[0], parts[1]
	fullName := func(sub string) string {
		if sub == "" {
			return domain
		}
		return sub + "." + domain
	}
	reply := func(v map[string]any) {
		w.Header().Set("Content-Type", "application/json")
		v["status"] = "SUCCESS"
		_ = json.NewEncoder(w).Encode(v)
	}
	ttl := func() string {
		if t := str("ttl"); t != "" {
			return t
		}
		return "600"
	}

	switch op {
	case "create":
		f.nextID++
		id := strconv.Itoa(f.nextID)
		f.records[id] = map[string]string{
			"id": id, "name": fullName(str("name")), "type": str("type"),
			"content": str("content"), "ttl": ttl(), "prio": "0",
		}
		reply(map[string]any{"id": f.nextID})
	case "edit":
		f.edits = append(f.edits, body)
		rec := f.records[parts[2]]
		rec["name"] = fullName(str("name"))
		rec["type"], rec["content"], rec["ttl"] = str("type"), str("content"), ttl()
		reply(map[string]any{})
	case "retrieve":
		rec, ok := f.records[parts[2]]
		if !ok {
			reply(map[string]any{"records": []any{}})
			return
		}
		reply(map[string]any{"records": []any{rec}})
	case "delete":
		delete(f.records, parts[2])
		reply(map[string]any{})
	default:
		http.NotFound(w, r)
	}
}

// An in-place edit of a subdomain record must leave it on its subdomain.
// Before the fix, Update sent the computed (unknown, so empty) full name and
// the record landed on the apex.
func TestDnsRecordResource_UpdateKeepsSubdomain(t *testing.T) {
	srv := newFakePorkbun(t)
	t.Setenv("PORKBUN_BASE_URL", srv.URL+"/api/json")
	t.Setenv("PORKBUN_API_KEY", "pk1_fake")
	t.Setenv("PORKBUN_SECRET_KEY", "sk1_fake")

	rn := "porkbun_dns_record.test"
	cfg := func(sub, content string) string {
		s := `resource "porkbun_dns_record" "test" {
  domain  = "example.com"
  type    = "A"
  content = "` + content + `"
`
		if sub != "" {
			s += `  subdomain = "` + sub + `"
`
		}
		return s + "}\n"
	}
	checks := func(sub, name, content string) []statecheck.StateCheck {
		var subCheck knownvalue.Check = knownvalue.Null()
		if sub != "" {
			subCheck = knownvalue.StringExact(sub)
		}
		return []statecheck.StateCheck{
			statecheck.ExpectKnownValue(rn, tfjsonpath.New("subdomain"), subCheck),
			statecheck.ExpectKnownValue(rn, tfjsonpath.New("name"), knownvalue.StringExact(name)),
			statecheck.ExpectKnownValue(rn, tfjsonpath.New("content"), knownvalue.StringExact(content)),
		}
	}
	inPlace := resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{
		plancheck.ExpectResourceAction(rn, plancheck.ResourceActionUpdate),
		// The full name is fixed by domain + subdomain, so it is known at plan.
		plancheck.ExpectKnownValue(rn, tfjsonpath.New("name"), knownvalue.NotNull()),
	}}

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{Config: cfg("www", "192.0.2.1"), ConfigStateChecks: checks("www", "www.example.com", "192.0.2.1")},
			{Config: cfg("www", "192.0.2.2"), ConfigPlanChecks: inPlace, ConfigStateChecks: checks("www", "www.example.com", "192.0.2.2")},
			// Apex records still edit in place and stay on the apex.
			{Config: cfg("", "192.0.2.3"), ConfigStateChecks: checks("", "example.com", "192.0.2.3")},
			{Config: cfg("", "192.0.2.4"), ConfigPlanChecks: inPlace, ConfigStateChecks: checks("", "example.com", "192.0.2.4")},
		},
	})
}
