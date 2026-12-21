package job

import "testing"

const closableRollingInput = `{"request_id":"req-01","master_plan_id":"937f592a-9354-4ee4-8a5c-5b2593511001","as_of":"2030-02-23T12:00:00Z","scope":{"protocol":1,"kind":"target_only","origin":"chat","day":"2030-02-23","master_row_id":"row","master_revision":3,"start_week":9,"end_week":9,"earliest_date":"2030-02-25","week_starts":["2030-02-25"],"targets":["2030-02-25"],"omittable":[]}}`

func TestIsClosableRollingRequest(t *testing.T) {
	cases := []struct {
		name string
		row  *Job
		want bool
	}{
		{"scoped request", &Job{Type: RollingJobType, IdempotencyKey: "rolling:u-1:m-1:7:20300223", InputJSON: closableRollingInput}, true},
		{"keyless scoped request", &Job{Type: RollingJobType, InputJSON: closableRollingInput}, true},
		{"explicit retry", &Job{Type: RollingJobType, IdempotencyKey: "rolling:u-1:m-1:7:20300223:retry", InputJSON: closableRollingInput}, false},
		{"retry inside the key", &Job{Type: RollingJobType, IdempotencyKey: "rolling:target:u-1:retry:3:20300302:20300223", InputJSON: closableRollingInput}, false},
		{"legacy request", &Job{Type: RollingJobType, IdempotencyKey: "rolling:u-1:m-1:7:20300223", InputJSON: `{"request_id":"req-01","master_plan_id":"937f592a-9354-4ee4-8a5c-5b2593511001"}`}, false},
		{"malformed input", &Job{Type: RollingJobType, IdempotencyKey: "rolling:u-1:m-1:7:20300223", InputJSON: `{`}, false},
		{"future protocol", &Job{Type: RollingJobType, IdempotencyKey: "rolling:u-1:m-1:7:20300223", InputJSON: `{"scope":{"protocol":2}}`}, false},
		{"other job type carrying a scope", &Job{Type: "generate_maintenance", IdempotencyKey: "maintenance:u-1:20300223:20300223", InputJSON: closableRollingInput}, false},
	}
	for _, testCase := range cases {
		if got := IsClosableRollingRequest(testCase.row); got != testCase.want {
			t.Fatalf("%s: closable=%v want %v", testCase.name, got, testCase.want)
		}
	}
}

func TestDecodeRollingRequestSeparatesScopeFromMasterPlan(t *testing.T) {
	masterPlanID, scope, ok := DecodeRollingRequest(closableRollingInput)
	if !ok || masterPlanID != "937f592a-9354-4ee4-8a5c-5b2593511001" || scope == nil || scope.Kind != RollingScopeKindTargetOnly || *scope.MasterRevision != 3 {
		t.Fatalf("decoded master=%q scope=%+v ok=%v", masterPlanID, scope, ok)
	}
	if !scope.Covers([]string{"2030-02-25"}) {
		t.Fatalf("the target week must be covered")
	}
	if scope.Covers([]string{"2030-02-25", "2030-03-04"}) || scope.Covers([]string{"2030-03-04"}) || scope.Covers(nil) {
		t.Fatalf("target_only covers exactly its target week")
	}
	masterPlanID, scope, ok = DecodeRollingRequest(`{"request_id":"r","scope":{"protocol":1,"kind":"block","origin":"scan","day":"2030-01-12","master_row_id":"row","master_revision":3,"start_week":2,"end_week":3,"earliest_date":"2030-01-13","week_starts":["2030-01-07","2030-01-14"],"targets":["2030-01-07","2030-01-14"],"omittable":["2030-01-07"],"spoof":true}}`)
	if ok || scope != nil || masterPlanID != "" {
		t.Fatalf("unknown scope fields must be rejected: ok=%v scope=%+v", ok, scope)
	}

	block := `{"request_id":"r","master_plan_id":"m-1","scope":{"protocol":1,"kind":"block","origin":"scan","day":"2030-01-12","master_row_id":"row","master_revision":3,"start_week":2,"end_week":3,"earliest_date":"2030-01-13","week_starts":["2030-01-07","2030-01-14"],"targets":["2030-01-07","2030-01-14"],"omittable":["2030-01-07"]}}`
	masterPlanID, scope, ok = DecodeRollingRequest(block)
	if !ok || masterPlanID != "m-1" || scope == nil || scope.Kind != RollingScopeKindBlock || !scope.Covers([]string{"2030-01-14"}) || !scope.Covers([]string{"2030-01-07", "2030-01-14"}) {
		t.Fatalf("block scope decoded master=%q scope=%+v ok=%v", masterPlanID, scope, ok)
	}
	if scope.Covers([]string{"2030-01-21"}) || scope.Covers([]string{"2030-01-07", "2030-01-21"}) {
		t.Fatalf("a block scope covers only its own weeks")
	}
}
