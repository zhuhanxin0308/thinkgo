package openapi_test

import (
	"bytes"
	"encoding/json"
	"flag"
	"net/http"
	"os"
	"testing"

	"github.com/getkin/kin-openapi/openapi3"
	"github.com/zhuhanxin0308/thinkgo/v3/binding"
	"github.com/zhuhanxin0308/thinkgo/v3/openapi"
)

var updateBindingContract = flag.Bool("update-binding-contract", false, "rewrite the reviewed typed OpenAPI fixture")

type contractPatchInput struct {
	ID     uint64                   `path:"id" validate:"gt:0"`
	Trace  string                   `header:"X-Trace"`
	Labels []string                 `query:"label"`
	Name   binding.Optional[string] `json:"name" doc:"Public label."`
	Limit  uint16                   `json:"limit" default:"20" validate:"between:1,50"`
}
type contractPatchOutput struct {
	ID   uint64  `json:"id,string"`
	Name *string `json:"name,omitempty"`
}

// Public binding rules feed the served OpenAPI document. Keep JSON integers exact;
// object ordering and indentation are not compatibility commitments.
func TestTypedBindingContractGolden(t *testing.T) {
	registry, err := openapi.NewRegistry(openapi3.Info{Title: "Binding contract fixture", Version: "1"})
	if err != nil {
		t.Fatal(err)
	}
	if err := openapi.RegisterTyped[contractPatchInput, contractPatchOutput](registry, http.MethodPatch, "/items/:id", "patchItem", http.StatusOK); err != nil {
		t.Fatal(err)
	}
	data, err := registry.JSON(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	var doc map[string]any
	if err := dec.Decode(&doc); err != nil {
		t.Fatal(err)
	}
	got, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	got = append(got, '\n')
	const fixture = "testdata/typed-binding-contract.golden.json"
	if *updateBindingContract {
		if err := os.WriteFile(fixture, got, 0644); err != nil {
			t.Fatal(err)
		}
		return
	}
	want, err := os.ReadFile(fixture)
	if err != nil {
		t.Fatal(err)
	}
	// Git worktrees may use CRLF. Do not treat that checkout convention as an API change.
	want = bytes.ReplaceAll(want, []byte("\r\n"), []byte("\n"))
	if !bytes.Equal(got, want) {
		gotLines, wantLines := bytes.Split(got, []byte("\n")), bytes.Split(want, []byte("\n"))
		for i := range min(len(gotLines), len(wantLines)) {
			if !bytes.Equal(gotLines[i], wantLines[i]) {
				t.Logf("first difference at line %d: want %s; got %s", i+1, wantLines[i], gotLines[i])
				break
			}
		}
		t.Fatalf("typed OpenAPI contract changed; review with go test ./openapi -run '^TestTypedBindingContractGolden$' -args -update-binding-contract and git diff -- %s", "openapi/"+fixture)
	}
}
