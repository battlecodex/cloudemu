package tablestorage

import (
	"bytes"
	"context"
	"flag"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stackshy/cloudemu/v2/config"
	cerrors "github.com/stackshy/cloudemu/v2/errors"
	"github.com/stackshy/cloudemu/v2/internal/servetest"
	tablestorageimpl "github.com/stackshy/cloudemu/v2/providers/azure/tablestorage"
	"github.com/stackshy/cloudemu/v2/server/wire/azurestorage"
	"github.com/stackshy/cloudemu/v2/services/tablestorage/driver"
)

var updateErrorsGolden = flag.Bool("update", false, "rewrite testdata/errors.golden from what today's error writers answer")

// TestErrorsGolden pins what this package's error writers answer today:
// every cerrors code through each writer that takes an error, every reason,
// exception, sentinel or message keyword a writer tells apart, and every
// explicit (status, code) pair a handler passes to a writer. An F1 commit may
// change only the codes it names; an m-commit changes nothing.
func TestErrorsGolden(t *testing.T) {
	var cases []servetest.ErrorCase

	add := func(section, name string, write func(w http.ResponseWriter, r *http.Request)) {
		cases = append(cases, servetest.ErrorCase{Section: section, Name: name, Write: write})
	}
	codes := func(writer string, write func(w http.ResponseWriter, r *http.Request, err error)) {
		for _, code := range []cerrors.Code{
			cerrors.NotFound, cerrors.AlreadyExists, cerrors.InvalidArgument, cerrors.FailedPrecondition, cerrors.PermissionDenied,
			cerrors.Throttled, cerrors.Internal, cerrors.Unimplemented, cerrors.ResourceExhausted, cerrors.Unavailable,
			cerrors.Unauthenticated, cerrors.Aborted,
		} {
			add(servetest.ErrorSectionCodes, writer+" "+code.String(), func(w http.ResponseWriter, r *http.Request) {
				write(w, r, cerrors.New(code, servetest.ErrorGoldenMessage))
			})
		}
	}
	reason := func(name string, write func(w http.ResponseWriter, r *http.Request)) {
		add(servetest.ErrorSectionReasons, name, write)
	}
	pair := func(name string, write func(w http.ResponseWriter, r *http.Request)) {
		add(servetest.ErrorSectionPairs, name, write)
	}

	codes("writeBatchFailure", func(w http.ResponseWriter, r *http.Request, err error) { writeBatchFailure(w, err) })
	codes("writeErr", func(w http.ResponseWriter, r *http.Request, err error) { writeErr(w, err) })
	reason("writeBatchFailure driver.ErrTableNotFound", func(w http.ResponseWriter, r *http.Request) { writeBatchFailure(w, driver.ErrTableNotFound) })
	reason("writeErr driver.ErrTableNotFound", func(w http.ResponseWriter, r *http.Request) { writeErr(w, driver.ErrTableNotFound) })
	pair("writeError 400 InvalidInput", func(w http.ResponseWriter, r *http.Request) {
		writeErr(w, cerrors.New(cerrors.InvalidArgument, servetest.ErrorGoldenMessage))
	})
	pair("writeError 400 InvalidResourceName", func(w http.ResponseWriter, r *http.Request) {
		writeErr(w, cerrors.NewReason(cerrors.InvalidArgument, azurestorage.ReasonInvalidResourceName, servetest.ErrorGoldenMessage))
	})
	pair("writeError 400 InvalidUri", func(w http.ResponseWriter, r *http.Request) {
		writeErr(w, cerrors.NewReason(cerrors.InvalidArgument, azurestorage.ReasonInvalidURI, servetest.ErrorGoldenMessage))
	})
	pair("writeError 400 InvalidXmlDocument", func(w http.ResponseWriter, r *http.Request) {
		writeErr(w, cerrors.NewReason(cerrors.InvalidArgument, azurestorage.ReasonInvalidXMLDocument, servetest.ErrorGoldenMessage))
	})
	pair("writeError 404 TableNotFound", func(w http.ResponseWriter, r *http.Request) {
		writeErr(w, cerrors.NewReason(cerrors.NotFound, azurestorage.ReasonTableNotFound, servetest.ErrorGoldenMessage))
	})
	pair("writeError 405 MethodNotAllowed", func(w http.ResponseWriter, r *http.Request) {
		writeErr(w, cerrors.NewReason(cerrors.Unimplemented, azurestorage.ReasonMethodNotAllowed, servetest.ErrorGoldenMessage))
	})
	pair("writeError 409 TableAlreadyExists", func(w http.ResponseWriter, r *http.Request) {
		writeErr(w, cerrors.NewReason(cerrors.AlreadyExists, azurestorage.ReasonTableAlreadyExists, servetest.ErrorGoldenMessage))
	})
	pair("writeError 501 NotImplemented", func(w http.ResponseWriter, r *http.Request) {
		writeErr(w, cerrors.New(cerrors.Unimplemented, servetest.ErrorGoldenMessage))
	})

	servetest.CheckErrorsGolden(t, "testdata/errors.golden", *updateErrorsGolden, cases)
}

// TestDeleteWithoutIfMatchRejected covers #2578: DELETE without If-Match
// returns 400 (both directly and inside $batch) and preserves the entities.
func TestDeleteWithoutIfMatchRejected(t *testing.T) {
	ctx := context.Background()
	store := tablestorageimpl.New(config.NewOptions())
	srv := httptest.NewServer(New(store))
	t.Cleanup(srv.Close)

	doReq := func(method, path, contentType, body string, headers map[string]string) (int, string) {
		t.Helper()

		req, err := http.NewRequestWithContext(ctx, method, srv.URL+path, strings.NewReader(body))
		if err != nil {
			t.Fatalf("new request: %v", err)
		}

		if contentType != "" {
			req.Header.Set("Content-Type", contentType)
		}

		for k, v := range headers {
			req.Header.Set(k, v)
		}

		resp, err := srv.Client().Do(req)
		if err != nil {
			t.Fatalf("do request: %v", err)
		}

		raw, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()

		return resp.StatusCode, string(raw)
	}

	if code, raw := doReq(http.MethodPost, "/Tables", "application/json", `{"TableName":"nums"}`, nil); code != http.StatusCreated {
		t.Fatalf("create table: %d (%s)", code, raw)
	}

	if code, raw := doReq(http.MethodPost, "/nums", "application/json", `{"PartitionKey":"p","RowKey":"1"}`, nil); code != http.StatusCreated {
		t.Fatalf("insert 1: %d (%s)", code, raw)
	}

	if code, raw := doReq(http.MethodPost, "/nums", "application/json", `{"PartitionKey":"p","RowKey":"2"}`, nil); code != http.StatusCreated {
		t.Fatalf("insert 2: %d (%s)", code, raw)
	}

	if code, raw := doReq(http.MethodDelete, "/nums(PartitionKey='p',RowKey='1')", "", "", nil); code != http.StatusBadRequest {
		t.Errorf("DELETE without If-Match = %d (%s), want 400", code, raw)
	}

	if code, _ := doReq(http.MethodGet, "/nums(PartitionKey='p',RowKey='1')", "", "", nil); code != http.StatusOK {
		t.Errorf("entity 1 missing after refused DELETE: status = %d", code)
	}

	batch := "--b1\r\nContent-Type: multipart/mixed; boundary=c1\r\n\r\n" +
		"--c1\r\nContent-Type: application/http\r\nContent-Transfer-Encoding: binary\r\n\r\n" +
		"DELETE /nums(PartitionKey='p',RowKey='2') HTTP/1.1\r\nContent-Length: 0\r\n\r\n\r\n" +
		"--c1--\r\n--b1--\r\n"

	_, batchResp := doReq(http.MethodPost, "/$batch", "multipart/mixed; boundary=b1", batch, nil)
	if !bytes.Contains([]byte(batchResp), []byte("HTTP/1.1 400 Bad Request")) {
		t.Errorf("batch DELETE without If-Match response = %q, want 400", batchResp)
	}

	if code, _ := doReq(http.MethodGet, "/nums(PartitionKey='p',RowKey='2')", "", "", nil); code != http.StatusOK {
		t.Errorf("entity 2 missing after refused batch DELETE: status = %d", code)
	}

	hdr := map[string]string{"If-Match": "*"}
	if code, raw := doReq(http.MethodDelete, "/nums(PartitionKey='p',RowKey='1')", "", "", hdr); code != http.StatusNoContent {
		t.Errorf("DELETE with If-Match * = %d (%s), want 204", code, raw)
	}
}
