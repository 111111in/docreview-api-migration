package eventcli

import (
	"example.com/docreview/provider"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"
)

type handlerTransport struct{ handler http.Handler }

func (h handlerTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	recorder := httptest.NewRecorder()
	h.handler.ServeHTTP(recorder, req)
	return recorder.Result(), nil
}

func TestSearchPreservesFiltersAndContent(t *testing.T) {
	client := &http.Client{Transport: handlerTransport{provider.Handler()}}
	got, err := Search(t.Context(), client, "https://api.example.test", []string{"invoice.paid"}, true)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got.Events, []string{"invoice.paid"}) || !got.WithContent {
		t.Fatalf("MIGRATION_REQUIRED: original filter/content options not applied: %+v", got)
	}
}
func TestIndependentExportKeepsItsFieldName(t *testing.T) {
	client := &http.Client{Transport: handlerTransport{provider.Handler()}}
	got, err := Export(t.Context(), client, "https://api.example.test", []string{"invoice.paid"})
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got.Events, []string{"invoice.paid"}) {
		t.Fatalf("unrelated export changed: %+v", got)
	}
}
