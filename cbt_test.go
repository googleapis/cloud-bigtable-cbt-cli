// Copyright 2016 Google LLC
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//      http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package main

import (
	"bytes"
	"context"
	"encoding/csv"
	"fmt"
	"hash/crc32"
	"math"
	"math/big"
	"net"
	"strconv"
	"strings"
	"testing"
	"time"

	"cloud.google.com/go/bigtable"
	btpb "cloud.google.com/go/bigtable/apiv2/bigtablepb"
	"cloud.google.com/go/bigtable/bttest"
	"github.com/google/go-cmp/cmp"
	"google.golang.org/api/option"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	timestamppb "google.golang.org/protobuf/types/known/timestamppb"
	wrapperspb "google.golang.org/protobuf/types/known/wrapperspb"
)

var (
	alwaysEqual = cmp.Comparer(func(_, _ interface{}) bool { return true })

	defaultCmpOptions = []cmp.Option{
		// Use proto.Equal for protobufs
		cmp.Comparer(proto.Equal),
		// Use big.Rat.Cmp for big.Rats
		cmp.Comparer(func(x, y *big.Rat) bool {
			if x == nil || y == nil {
				return x == y
			}
			return x.Cmp(y) == 0
		}),
		// NaNs compare equal
		cmp.FilterValues(func(x, y float64) bool {
			return math.IsNaN(x) && math.IsNaN(y)
		}, alwaysEqual),
		cmp.FilterValues(func(x, y float32) bool {
			return math.IsNaN(float64(x)) && math.IsNaN(float64(y))
		}, alwaysEqual),
	}
)

// Equal tests two values for equality.
func Equal(x, y interface{}, opts ...cmp.Option) bool {
	// Put default options at the end. Order doesn't matter.
	opts = append(opts[:len(opts):len(opts)], defaultCmpOptions...)
	return cmp.Equal(x, y, opts...)
}

func TestParseDuration(t *testing.T) {
	tests := []struct {
		in string
		// out or fail are mutually exclusive
		out  time.Duration
		fail bool
	}{
		{in: "10ms", out: 10 * time.Millisecond},
		{in: "3s", out: 3 * time.Second},
		{in: "60m", out: 60 * time.Minute},
		{in: "12h", out: 12 * time.Hour},
		{in: "7d", out: 168 * time.Hour},

		{in: "", fail: true},
		{in: "0", fail: true},
		{in: "7ns", fail: true},
		{in: "14mo", fail: true},
		{in: "3.5h", fail: true},
		{in: "106752d", fail: true}, // overflow
	}
	for _, tc := range tests {
		got, err := parseDuration(tc.in)
		if !tc.fail && err != nil {
			t.Errorf("parseDuration(%q) unexpectedly failed: %v", tc.in, err)
			continue
		}
		if tc.fail && err == nil {
			t.Errorf("parseDuration(%q) did not fail", tc.in)
			continue
		}
		if tc.fail {
			continue
		}
		if got != tc.out {
			t.Errorf("parseDuration(%q) = %v, want %v", tc.in, got, tc.out)
		}
	}
}

func TestParseArgs(t *testing.T) {
	got, err := parseArgs([]string{"a=1", "b=2"}, []string{"a", "b"})
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{"a": "1", "b": "2"}

	if !Equal(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}

	if _, err := parseArgs([]string{"a1"}, []string{"a1"}); err == nil {
		t.Error("malformed: got nil, want error")
	}
	if _, err := parseArgs([]string{"a=1"}, []string{"b"}); err == nil {
		t.Error("invalid: got nil, want error")
	}
}

func TestParseColumnsFilter(t *testing.T) {
	tests := []struct {
		in   string
		out  bigtable.Filter
		fail bool
	}{
		{
			in:  "columnA",
			out: bigtable.ColumnFilter("columnA"),
		},
		{
			in:  "familyA:columnA",
			out: bigtable.ChainFilters(bigtable.FamilyFilter("familyA"), bigtable.ColumnFilter("columnA")),
		},
		{
			in:  "columnA,columnB",
			out: bigtable.InterleaveFilters(bigtable.ColumnFilter("columnA"), bigtable.ColumnFilter("columnB")),
		},
		{
			in: "familyA:columnA,columnB",
			out: bigtable.InterleaveFilters(
				bigtable.ChainFilters(bigtable.FamilyFilter("familyA"), bigtable.ColumnFilter("columnA")),
				bigtable.ColumnFilter("columnB"),
			),
		},
		{
			in: "columnA,familyB:columnB",
			out: bigtable.InterleaveFilters(
				bigtable.ColumnFilter("columnA"),
				bigtable.ChainFilters(bigtable.FamilyFilter("familyB"), bigtable.ColumnFilter("columnB")),
			),
		},
		{
			in: "familyA:columnA,familyB:columnB",
			out: bigtable.InterleaveFilters(
				bigtable.ChainFilters(bigtable.FamilyFilter("familyA"), bigtable.ColumnFilter("columnA")),
				bigtable.ChainFilters(bigtable.FamilyFilter("familyB"), bigtable.ColumnFilter("columnB")),
			),
		},
		{
			in:  "familyA:",
			out: bigtable.FamilyFilter("familyA"),
		},
		{
			in:  ":columnA",
			out: bigtable.ColumnFilter("columnA"),
		},
		{
			in: ",:columnA,,familyB:columnB,",
			out: bigtable.InterleaveFilters(
				bigtable.ColumnFilter("columnA"),
				bigtable.ChainFilters(bigtable.FamilyFilter("familyB"), bigtable.ColumnFilter("columnB")),
			),
		},
		{
			in:   "familyA:columnA:cellA",
			fail: true,
		},
		{
			in:   "familyA::columnA",
			fail: true,
		},
	}

	for _, tc := range tests {
		got, err := parseColumnsFilter(tc.in)

		if !tc.fail && err != nil {
			t.Errorf("parseColumnsFilter(%q) unexpectedly failed: %v", tc.in, err)
			continue
		}
		if tc.fail && err == nil {
			t.Errorf("parseColumnsFilter(%q) did not fail", tc.in)
			continue
		}
		if tc.fail {
			continue
		}

		var cmpOpts cmp.Options
		cmpOpts =
			append(
				cmpOpts,
				cmp.AllowUnexported(bigtable.ChainFilters([]bigtable.Filter{}...)),
				cmp.AllowUnexported(bigtable.InterleaveFilters([]bigtable.Filter{}...)))

		if !cmp.Equal(got, tc.out, cmpOpts) {
			t.Errorf("parseColumnsFilter(%q) = %v, want %v", tc.in, got, tc.out)
		}
	}
}

// Check if we get a substring of the expected error.
// Returns "" if so, else returns the expected substring and error.
func matchesExpectedError(want string, err error) string {
	if err != nil {
		got := err.Error()
		if want == "" || !strings.Contains(got, want) {
			return fmt.Sprintf("expected error substr:%s, got:%s", want, got)
		}
	} else if want != "" {
		return fmt.Sprintf("expected error substr:%s", want)
	}
	return ""
}

func TestCsvImporterArgs(t *testing.T) {
	tests := []struct {
		in  []string
		out importerArgs
		err string
	}{
		{in: []string{"my-table", "my-file.csv"}, out: importerArgs{"", "", 500, 1, "now"}},
		{in: []string{"my-table", "my-file.csv", "app-profile="}, out: importerArgs{"", "", 500, 1, "now"}},
		{in: []string{"my-table", "my-file.csv", "app-profile=my-ap", "column-family=my-family", "batch-size=100", "workers=20"},
			out: importerArgs{"my-ap", "my-family", 100, 20, "now"}},

		{in: []string{}, err: "usage: cbt import <table-id> <input-file> [app-profile=<app-profile-id>] [column-family=<family-name>] [batch-size=<500>] [workers=<1>] [timestamp=<now|value-encoded>]"},
		{in: []string{"my-table", "my-file.csv", "column-family="}, err: "column-family cannot be ''"},
		{in: []string{"my-table", "my-file.csv", "batch-size=-5"}, err: "batch-size must be > 0 and <= 100000"},
		{in: []string{"my-table", "my-file.csv", "batch-size=5000000"}, err: "batch-size must be > 0 and <= 100000"},
		{in: []string{"my-table", "my-file.csv", "batch-size=nan"}, err: "batch-size must be > 0 and <= 100000"},
		{in: []string{"my-table", "my-file.csv", "batch-size="}, err: "batch-size must be > 0 and <= 100000"},
		{in: []string{"my-table", "my-file.csv", "workers=0"}, err: "workers must be > 0, err:%!s(<nil>)"},
		{in: []string{"my-table", "my-file.csv", "workers=nan"}, err: "workers must be > 0, err:strconv.Atoi: parsing \"nan\": invalid syntax"},
		{in: []string{"my-table", "my-file.csv", "workers="}, err: "workers must be > 0, err:strconv.Atoi: parsing \"\": invalid syntax"},
	}
	for _, tc := range tests {
		got, err := parseImporterArgs(context.Background(), tc.in)
		if e := matchesExpectedError(tc.err, err); e != "" {
			t.Errorf("%s", e)
			continue
		}
		if tc.err != "" {
			continue // received expected error, do not parse below
		}
		if got.appProfile != tc.out.appProfile ||
			got.fam != tc.out.fam ||
			got.sz != tc.out.sz ||
			got.workers != tc.out.workers {
			t.Errorf("parseImportArgs(%q) did not fail, out: %+v", tc.in, got)
		}
	}
}

func transformToCsvBuffer(data [][]string) ([]byte, error) {
	if len(data) == 0 {
		return nil, fmt.Errorf("Data cannot be empty")
	}
	var buf bytes.Buffer
	csvWriter := csv.NewWriter(&buf)
	if err := csvWriter.WriteAll(data); err != nil {
		return nil, err
	}
	csvWriter.Flush()
	if err := csvWriter.Error(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func TestCsvHeaderParser(t *testing.T) {
	tests := []struct {
		label    string
		iData    [][]string
		iFam     string
		oFams    []string
		oCols    []string
		nextLine []string
		err      string
	}{
		{label: "extend-family-gap",
			iData:    [][]string{{"", "my-family", "", "my-family-2"}, {"", "col-1", "col-2", "col-3"}, {"rk-1", "A", "", ""}},
			iFam:     "",
			oFams:    []string{"", "my-family", "my-family", "my-family-2"},
			oCols:    []string{"", "col-1", "col-2", "col-3"},
			nextLine: []string{"rk-1", "A", "", ""}},
		{label: "handle-family-arg",
			iData:    [][]string{{"", "col-1", "col-2"}, {"rk-1", "A", ""}},
			iFam:     "arg-family",
			oFams:    []string{"", "arg-family", "arg-family"},
			oCols:    []string{"", "col-1", "col-2"},
			nextLine: []string{"rk-1", "A", ""}},

		{label: "eof-header-family",
			iData: [][]string{{""}},
			iFam:  "",
			err:   "family header reader error:EOF"},
		{label: "eof-header-column",
			iData: [][]string{{""}, {""}},
			iFam:  "arg-family",
			err:   "columns header reader error:EOF"},
		{label: "rowkey-in-header-row",
			iData: [][]string{{"ABC", "my-family", ""}},
			iFam:  "arg-family",
			err:   "the first column must be empty for column-family and column name rows"},
		{label: "blank-first-headers",
			iData: [][]string{{"", "", ""}},
			iFam:  "arg-family",
			err:   "the second column (first data column) must have values for column family and column name rows if present"},
	}

	for _, tc := range tests {
		// create in memory csv like file
		byteData, err := transformToCsvBuffer(tc.iData)
		if err != nil {
			t.Fatal(err)
		}
		reader := csv.NewReader(bytes.NewReader(byteData))

		fams, cols, err := parseCsvHeaders(reader, tc.iFam)
		if e := matchesExpectedError(tc.err, err); e != "" {
			t.Errorf("%s %s", tc.label, e)
			continue
		}
		if tc.err != "" {
			continue // received expected error, do not parse below
		}

		line, _ := reader.Read()
		if err != nil {
			t.Errorf("Next line for reader error, got: %q, expect: %q, error:%s", line, tc.nextLine, err)
			continue
		}
		if len(fams) != len(tc.oFams) ||
			len(cols) != len(tc.oCols) ||
			len(line) != len(tc.nextLine) {
			t.Errorf("parseCsvHeaders() did not fail, incorrect output sizes found, fams: %d, cols:%d, line:%d", len(fams), len(cols), len(line))
			continue
		}
		for i, f := range fams {
			if f != tc.oFams[i] {
				t.Errorf("Incorrect column families idx:%d, got: %q, want %q", i, fams[i], tc.oFams[i])
				continue
			}
		}
		for i, c := range cols {
			if c != tc.oCols[i] {
				t.Errorf("parseCsvHeaders() did not fail for column names idx:%d, got: %q, want %q", i, cols[i], tc.oCols[i])
				continue
			}
		}
		for i, v := range line {
			if v != tc.nextLine[i] {
				t.Errorf("parseCsvHeaders() did not fail for next line idx:%d, got: %q, want %q", i, cols[i], tc.oCols[i])
				continue
			}
		}
	}
}

func setupEmulator(t *testing.T, tables, families []string) (context.Context, *bigtable.Client) {
	srv, err := bttest.NewServer("localhost:0")
	if err != nil {
		t.Fatalf("Error starting bttest server: %s", err)
	}

	ctx := context.Background()

	conn, err := grpc.Dial(srv.Addr, grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatalf("Error %s", err)
	}

	proj, instance := "proj", "instance"
	adminClient, err := bigtable.NewAdminClient(ctx, proj, instance, option.WithGRPCConn(conn))
	if err != nil {
		t.Fatalf("Error %s", err)
	}

	for _, ta := range tables {
		if err = adminClient.CreateTable(ctx, ta); err != nil {
			t.Fatalf("Error %s", err)
		}
		for _, f := range families {
			if err = adminClient.CreateColumnFamily(ctx, ta, f); err != nil {
				t.Fatalf("Error %s", err)
			}
		}
	}

	client, err := bigtable.NewClient(ctx, proj, instance, option.WithGRPCConn(conn))
	if err != nil {
		t.Fatalf("Error %s", err)
	}

	return ctx, client
}

func validateData(ctx context.Context, tbl *bigtable.Table, tstype string, fams, cols []string, rowData [][]string) error {
	// vaildate table entries, valMap["rowkey:family:column"] = mutation value
	valMap := make(map[string]string)
	for _, row := range rowData {
		for i, val := range row {
			if i > 0 && val != "" {
				valMap[row[0]+":"+fams[i]+":"+cols[i]] = val
			}
		}
	}
	for _, data := range rowData {
		row, err := tbl.ReadRow(ctx, data[0])
		if err != nil {
			return err
		}
		for _, cf := range row {
			for _, column := range cf {
				k := data[0] + ":" + string(column.Column)
				v, ok := valMap[k]
				if tstype == "value-encoded" {
					if i := strings.LastIndex(v, "@"); i >= 0 {
						if _, err := strconv.ParseInt(v[i+1:], 0, 64); err == nil {
							v = v[:i]
						}
					}
				}
				if ok && v == string(column.Value) {
					delete(valMap, k)
				}
			}
		}
	}
	if len(valMap) != 0 {
		return fmt.Errorf("Data didn't match after read, not found %v", valMap)
	}
	return nil
}

func TestCsvParseAndWrite(t *testing.T) {
	ctx, client := setupEmulator(t, []string{"my-table"}, []string{"my-family", "my-family-2"})

	tbl := client.Open("my-table")
	fams := []string{"", "my-family", "my-family-2"}
	cols := []string{"", "col-1", "col-2"}
	rowData := [][]string{
		{"rk-0", "A", "B"},
		{"rk-1", "", "C"},
	}

	byteData, err := transformToCsvBuffer(rowData)
	if err != nil {
		t.Fatal(err)
	}
	reader := csv.NewReader(bytes.NewReader(byteData))

	sr := safeReader{r: reader}
	if err = sr.parseAndWrite(ctx, tbl, "now", fams, cols, 1, 1, 1); err != nil {
		t.Fatalf("parseAndWrite() failed unexpectedly, error:%s", err)
	}
	if err := validateData(ctx, tbl, "now", fams, cols, rowData); err != nil {
		t.Fatalf("Read back validation error:%s", err)
	}
}

func TestPrintRowWithHighTimestamp(t *testing.T) {
	ctx, client := setupEmulator(t, []string{"my-table"}, []string{"my-family"})
	tbl := client.Open("my-table")
	mut := bigtable.NewMutation()

	loc, err := time.LoadLocation("US/Pacific")
	if err != nil {
		t.Fatalf("Failed to load timezone: %v", err)
	}

	// a timestamp that is just over int64 max in nanoseconds
	mut.Set("my-family", "foo", 9223372036855000, []byte("bar"))
	err = tbl.Apply(ctx, "my-key", mut)
	if err != nil {
		t.Fatalf("Could not write some rows to prepare the test.")
	}
	row, err := tbl.ReadRow(ctx, "my-key")
	var sb strings.Builder
	printRowAtTimezone(row, &sb, loc)

	expected := "@ 2262/04/11-16:47:16.855000"
	if !strings.Contains(sb.String(), expected) {
		t.Fatalf("Could not find correct timestamp string in printRow result.\nExpected a string containing: %s\nGot: %s", expected, sb.String())
	}
}

func TestCsvParseAndWriteBadFamily(t *testing.T) {
	ctx, client := setupEmulator(t, []string{"my-table"}, []string{"my-family"})

	tbl := client.Open("my-table")
	fams := []string{"", "my-family", "not-my-family"}
	cols := []string{"", "col-1", "col-2"}
	rowData := [][]string{
		{"rk-0", "A", "B"},
		{"rk-1", "", "C"},
	}

	byteData, err := transformToCsvBuffer(rowData)
	if err != nil {
		t.Fatal(err)
	}
	reader := csv.NewReader(bytes.NewReader(byteData))

	sr := safeReader{r: reader}
	if err = sr.parseAndWrite(ctx, tbl, "now", fams, cols, 1, 1, 1); err == nil {
		t.Fatalf("parseAndWrite() should have failed with non-existant column family")
	}
}

func TestCsvParseAndWriteDuplicateRowkeys(t *testing.T) {
	ctx, client := setupEmulator(t, []string{"my-table"}, []string{"my-family"})

	tbl := client.Open("my-table")
	fams := []string{"", "my-family", "my-family"}
	cols := []string{"", "col-1", "col-2"}
	rowData := [][]string{
		{"rk-0", "A", ""},
		{"rk-0", "", "B"},
		{"rk-0", "C", ""},
	}

	byteData, err := transformToCsvBuffer(rowData)
	if err != nil {
		t.Fatal(err)
	}
	reader := csv.NewReader(bytes.NewReader(byteData))

	sr := safeReader{r: reader}
	if err = sr.parseAndWrite(ctx, tbl, "now", fams, cols, 1, 1, 1); err != nil {
		t.Fatalf("parseAndWrite() should not have failed for duplicate rowkeys: %s", err)
	}

	// the "A" not present result is expected, the emulator only keeps 1 version
	valMap := map[string]bool{"rk-0:my-family:col-2:B": true, "rk-0:my-family:col-1:C": true}
	row, err := tbl.ReadRow(ctx, "rk-0")
	if err != nil {
		t.Errorf("error %s", err)
	}
	for _, cf := range row { // each column family in row
		for _, column := range cf { // each cf:column, aka each mutation
			k := "rk-0:" + string(column.Column) + ":" + string(column.Value)
			_, ok := valMap[k]
			if ok {
				delete(valMap, k)
				continue
			}
			t.Errorf("row data not found for %s\n", k)
		}
	}

	if len(valMap) != 0 {
		t.Fatalf("values were not present in table: %v", valMap)
	}
}

func TestCsvToCbt(t *testing.T) {
	tests := []struct {
		label        string
		ia           importerArgs
		csvData      [][]string
		expectedFams []string
		dataStartIdx int
	}{
		{
			label: "has-column-families",
			ia:    importerArgs{fam: "", sz: 1, workers: 1, timestamp: "now"},
			csvData: [][]string{
				{"", "my-family", ""},
				{"", "col-1", "col-2"},
				{"rk-0", "A", ""},
				{"rk-1", "", "B"},
				{"rk-2", "", ""},
				{"rk-3", "C", ""},
			},
			expectedFams: []string{"", "my-family", "my-family"},
			dataStartIdx: 2,
		},
		{
			label: "no-column-families",
			ia:    importerArgs{fam: "arg-family", sz: 1, workers: 1, timestamp: "now"},
			csvData: [][]string{
				{"", "col-1", "col-2"},
				{"rk-0", "A", ""},
				{"rk-1", "", "B"},
				{"rk-2", "", ""},
				{"rk-3", "C", "D"},
			},
			expectedFams: []string{"", "arg-family", "arg-family"},
			dataStartIdx: 1,
		},
		{
			label: "larger-batches",
			ia:    importerArgs{fam: "arg-family", sz: 100, workers: 1, timestamp: "now"},
			csvData: [][]string{
				{"", "col-1", "col-2"},
				{"rk-0", "A", ""},
				{"rk-1", "", "B"},
				{"rk-2", "", ""},
				{"rk-3", "C", "D"},
			},
			expectedFams: []string{"", "arg-family", "arg-family"},
			dataStartIdx: 1,
		},
		{
			label: "many-workers",
			ia:    importerArgs{fam: "arg-family", sz: 1, workers: 20, timestamp: "now"},
			csvData: [][]string{
				{"", "col-1", "col-2"},
				{"rk-0", "A", ""},
				{"rk-1", "", "B"},
				{"rk-2", "", ""},
				{"rk-3", "C", "D"},
			},
			expectedFams: []string{"", "arg-family", "arg-family"},
			dataStartIdx: 1,
		},
		{
			label: "value-encoded-timestamp",
			ia:    importerArgs{fam: "", sz: 1, workers: 1, timestamp: "value-encoded"},
			csvData: [][]string{
				{"", "my-family", ""},
				{"", "col-1", "col-2"},
				{"rk-0", "A@1577862000000000", ""},
				{"rk-1", "", "B"},
				{"rk-2", "", ""},
				{"rk-3", "", "C@1430823905000000"},
			},
			expectedFams: []string{"", "my-family", "my-family"},
			dataStartIdx: 2,
		},
		{
			label: "now-timestamp",
			ia:    importerArgs{fam: "", sz: 1, workers: 1, timestamp: "now"},
			csvData: [][]string{
				{"", "my-family", ""},
				{"", "col-1", "col-2"},
				{"rk-0", "A@1577862000000000", ""},
				{"rk-1", "", "B"},
				{"rk-2", "", ""},
				{"rk-3", "", "C@1430823905000000"},
			},
			expectedFams: []string{"", "my-family", "my-family"},
			dataStartIdx: 2,
		},
	}

	for _, tc := range tests {
		ctx, client := setupEmulator(t, []string{"my-table"}, []string{"my-family", "arg-family"})
		tbl := client.Open("my-table")

		byteData, err := transformToCsvBuffer(tc.csvData)
		if err != nil {
			t.Fatal(err)
		}
		reader := csv.NewReader(bytes.NewReader(byteData))

		importCSV(ctx, tbl, reader, tc.ia)

		if err := validateData(ctx, tbl, tc.ia.timestamp, tc.expectedFams, tc.csvData[tc.dataStartIdx-1], tc.csvData[tc.dataStartIdx:]); err != nil {
			t.Fatalf("Read back validation error: %s", err)
		}
	}
}

func TestParseColumnFamily(t *testing.T) {
	expectedGc := bigtable.IntersectionPolicy(bigtable.MaxVersionsPolicy(2), bigtable.MaxAgePolicy(time.Hour))
	expectedType := bigtable.AggregateType{Input: bigtable.Int64Type{}, Aggregator: bigtable.SumAggregator{}}

	var tests = []struct {
		name   string
		input  string
		id     string
		family bigtable.Family
	}{
		{name: "simple", input: "family1", id: "family1", family: bigtable.Family{GCPolicy: bigtable.NoGcPolicy()}},
		{name: "gc policy only", input: "family1:(((maxversions=2 and (maxage=1h))))",
			id:     "family1",
			family: bigtable.Family{GCPolicy: expectedGc}},
		{name: "type only", input: "family1:never:intsum", id: "family1", family: bigtable.Family{GCPolicy: bigtable.NoGcPolicy(), ValueType: expectedType}},
		{name: "gc policy and type", input: "family1:(((maxversions=2 and (maxage=1h)))):intsum", id: "family1", family: bigtable.Family{GCPolicy: expectedGc, ValueType: expectedType}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			id, family, err := parseFamilyText(tt.input)
			if err != nil {
				t.Error(err)
			}
			if id != tt.id {
				t.Errorf("got %s, want %s", id, tt.id)
			}
			if !cmp.Equal(family, tt.family, cmp.AllowUnexported(bigtable.IntersectionPolicy(), bigtable.UnionPolicy())) {
				t.Errorf("got %s, want %s", family, tt.family)
			}

		})
	}
}

type fakeSQLServer struct {
	btpb.UnimplementedBigtableServer
	executeErr error
	rows       []*btpb.Value
}

func (s *fakeSQLServer) PrepareQuery(context.Context, *btpb.PrepareQueryRequest) (*btpb.PrepareQueryResponse, error) {
	return &btpb.PrepareQueryResponse{
		PreparedQuery: []byte("prepared"),
		ValidUntil:    timestamppb.New(time.Now().Add(time.Hour)),
		Metadata: &btpb.ResultSetMetadata{
			Schema: &btpb.ResultSetMetadata_ProtoSchema{
				ProtoSchema: &btpb.ProtoSchema{
					Columns: []*btpb.ColumnMetadata{
						{
							Name: "col",
							Type: &btpb.Type{Kind: &btpb.Type_StringType{StringType: &btpb.Type_String{}}},
						},
					},
				},
			},
		},
	}, nil
}

func (s *fakeSQLServer) ExecuteQuery(_ *btpb.ExecuteQueryRequest, stream btpb.Bigtable_ExecuteQueryServer) error {
	if s.executeErr != nil {
		return s.executeErr
	}
	if len(s.rows) > 0 {
		batchData := mustMarshalProtoRows(s.rows)
		checksum := crc32.Checksum(batchData, crc32.MakeTable(crc32.Castagnoli))
		if err := stream.Send(&btpb.ExecuteQueryResponse{
			Response: &btpb.ExecuteQueryResponse_Results{
				Results: &btpb.PartialResultSet{
					PartialRows: &btpb.PartialResultSet_ProtoRowsBatch{
						ProtoRowsBatch: &btpb.ProtoRowsBatch{
							BatchData: batchData,
						},
					},
					BatchChecksum: &checksum,
					ResumeToken:   []byte("tok"),
				},
			},
		}); err != nil {
			return err
		}
	}
	return nil
}

func mustMarshalProtoRows(values []*btpb.Value) []byte {
	b, err := proto.Marshal(&btpb.ProtoRows{Values: values})
	if err != nil {
		panic(err)
	}
	return b
}

func setupTestBigtableClient(t *testing.T, srv btpb.BigtableServer, conf bigtable.ClientConfig) *bigtable.Client {
	t.Helper()
	lis, err := net.Listen("tcp", "localhost:0")
	if err != nil {
		t.Fatalf("net.Listen() failed: %v", err)
	}
	grpcSrv := grpc.NewServer()
	btpb.RegisterBigtableServer(grpcSrv, srv)
	go grpcSrv.Serve(lis)
	t.Cleanup(func() {
		grpcSrv.Stop()
		lis.Close()
	})

	conn, err := grpc.Dial(lis.Addr().String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatalf("grpc.Dial(%q) failed: %v", lis.Addr().String(), err)
	}
	t.Cleanup(func() { conn.Close() })

	client, err := bigtable.NewClientWithConfig(context.Background(), "proj", "instance", conf, option.WithGRPCConn(conn))
	if err != nil {
		t.Fatalf("bigtable.NewClientWithConfig() failed: %v", err)
	}
	t.Cleanup(func() { client.Close() })
	return client
}

func TestExecuteSqlExecuteError(t *testing.T) {
	srv := &fakeSQLServer{
		executeErr: status.Error(codes.PermissionDenied, "Access denied"),
	}
	client := setupTestBigtableClient(t, srv, bigtable.ClientConfig{})

	var out bytes.Buffer
	err := executeSql(context.Background(), client, "SELECT * FROM mytable LIMIT 1", &out)
	if got, want := status.Code(err), codes.PermissionDenied; got != want {
		t.Fatalf("executeSql() status code = %v (err=%v), want %v", got, err, want)
	}
	if out.Len() != 0 {
		t.Errorf("executeSql() wrote unexpected output on error: %q", out.String())
	}
}

func TestExecuteSqlSuccess(t *testing.T) {
	srv := &fakeSQLServer{
		rows: []*btpb.Value{
			{Kind: &btpb.Value_StringValue{StringValue: "hello"}},
		},
	}
	client := setupTestBigtableClient(t, srv, bigtable.ClientConfig{})

	var out bytes.Buffer
	if err := executeSql(context.Background(), client, "SELECT col FROM mytable LIMIT 1", &out); err != nil {
		t.Fatalf("executeSql() unexpectedly failed: %v", err)
	}
	if !strings.Contains(out.String(), "hello") {
		t.Errorf("executeSql() output = %q, want substring %q", out.String(), "hello")
	}
}

type fakeReadRowsServer struct {
	btpb.UnimplementedBigtableServer
	gotReq    *btpb.ReadRowsRequest
	responses []*btpb.ReadRowsResponse
	readErr   error
}

func (s *fakeReadRowsServer) ReadRows(req *btpb.ReadRowsRequest, stream btpb.Bigtable_ReadRowsServer) error {
	s.gotReq = proto.Clone(req).(*btpb.ReadRowsRequest)
	if s.readErr != nil {
		return s.readErr
	}
	for _, resp := range s.responses {
		if err := stream.Send(resp); err != nil {
			return err
		}
	}
	return nil
}

func TestReadMVCommandRegistered(t *testing.T) {
	for _, cmd := range commands {
		if cmd.Name == "readmv" {
			if cmd.do == nil {
				t.Errorf("commands[readmv].do = nil, want non-nil")
			}
			if cmd.Required != ProjectAndInstanceRequired {
				t.Errorf("commands[readmv].Required = %v, want %v", cmd.Required, ProjectAndInstanceRequired)
			}
			if !strings.Contains(cmd.Usage, "cbt readmv <materialized-view-id>") {
				t.Errorf("commands[readmv].Usage = %q, want prefix usage for <materialized-view-id>", cmd.Usage)
			}
			return
		}
	}
	t.Fatal("commands does not contain readmv")
}

func TestParseReadParams(t *testing.T) {
	tests := []struct {
		name                string
		args                []string
		allowAuthorizedView bool
		wantErr             bool
		wantAppProfile      string
		wantAuthorizedView  string
		wantIncludeStats    string
		wantFormatFile      string
	}{
		{
			name:                "read_allows_authorized_view",
			args:                []string{"authorized-view=av1", "app-profile=ap1"},
			allowAuthorizedView: true,
			wantAppProfile:      "ap1",
			wantAuthorizedView:  "av1",
		},
		{
			name:                "readmv_rejects_authorized_view",
			args:                []string{"authorized-view=av1"},
			allowAuthorizedView: false,
			wantErr:             true,
		},
		{
			name:    "limit_rejected",
			args:    []string{"limit=z"},
			wantErr: true,
		},
		{
			name:    "start_and_prefix_conflict",
			args:    []string{"start=a", "prefix=b"},
			wantErr: true,
		},
		{
			name:    "end_and_prefix_conflict",
			args:    []string{"end=z", "prefix=b"},
			wantErr: true,
		},
		{
			name:    "bad_count",
			args:    []string{"count=abc"},
			wantErr: true,
		},
		{
			name:    "bad_reversed",
			args:    []string{"reversed=maybe"},
			wantErr: true,
		},
		{
			name:    "bad_include_stats",
			args:    []string{"include-stats=summary"},
			wantErr: true,
		},
		{
			name:    "bad_cells_per_column",
			args:    []string{"cells-per-column=notanint"},
			wantErr: true,
		},
		{
			name:    "bad_keys_only",
			args:    []string{"keys-only=maybe"},
			wantErr: true,
		},
		{
			name: "valid_readmv_args",
			args: []string{
				"prefix=phone",
				"columns=stats_summary:os_name",
				"count=5",
				"cells-per-column=1",
				"regex=phone.*",
				"reversed=true",
				"keys-only=true",
				"include-stats=full",
				"app-profile=mv-profile",
				"format-file=fmt.yml",
			},
			allowAuthorizedView: false,
			wantAppProfile:      "mv-profile",
			wantIncludeStats:    "full",
			wantFormatFile:      "fmt.yml",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := parseReadParams(tc.args, tc.allowAuthorizedView)
			if (err != nil) != tc.wantErr {
				t.Fatalf("parseReadParams(%v, %t) err = %v, wantErr %t", tc.args, tc.allowAuthorizedView, err, tc.wantErr)
			}
			if err != nil {
				return
			}
			if got.appProfile != tc.wantAppProfile || got.authorizedView != tc.wantAuthorizedView || got.includeStats != tc.wantIncludeStats || got.formatFile != tc.wantFormatFile {
				t.Errorf("parseReadParams(%v, %t) = (appProfile=%q, authorizedView=%q, includeStats=%q, formatFile=%q), want (%q, %q, %q, %q)",
					tc.args, tc.allowAuthorizedView,
					got.appProfile, got.authorizedView, got.includeStats, got.formatFile,
					tc.wantAppProfile, tc.wantAuthorizedView, tc.wantIncludeStats, tc.wantFormatFile)
			}
		})
	}
}

func TestReadRowsMaterializedView(t *testing.T) {
	srv := &fakeReadRowsServer{
		responses: []*btpb.ReadRowsResponse{
			{
				Chunks: []*btpb.ReadRowsResponse_CellChunk{
					{
						RowKey:          []byte("phone#1"),
						FamilyName:      wrapperspb.String("stats_summary"),
						Qualifier:       wrapperspb.Bytes([]byte("os_name")),
						TimestampMicros: 1700000000000000,
						Value:           []byte("android"),
						RowStatus:       &btpb.ReadRowsResponse_CellChunk_CommitRow{CommitRow: true},
					},
				},
				RequestStats: &btpb.RequestStats{
					StatsView: &btpb.RequestStats_FullReadStatsView{
						FullReadStatsView: &btpb.FullReadStatsView{
							ReadIterationStats: &btpb.ReadIterationStats{
								RowsSeenCount:      2,
								RowsReturnedCount:  1,
								CellsSeenCount:     3,
								CellsReturnedCount: 1,
							},
							RequestLatencyStats: &btpb.RequestLatencyStats{},
						},
					},
				},
			},
		},
	}
	client := setupTestBigtableClient(t, srv, bigtable.ClientConfig{AppProfile: "mv-profile"})
	params, err := parseReadParams([]string{
		"prefix=phone",
		"columns=stats_summary:os_name",
		"count=1",
		"cells-per-column=1",
		"reversed=true",
		"include-stats=full",
		"app-profile=mv-profile",
	}, false)
	if err != nil {
		t.Fatalf("parseReadParams() failed: %v", err)
	}

	var out bytes.Buffer
	if err := readRows(t.Context(), client.OpenMaterializedView("my-mv"), params, &out); err != nil {
		t.Fatalf("readRows() failed: %v", err)
	}
	if srv.gotReq == nil {
		t.Fatal("fakeReadRowsServer.ReadRows was not called")
	}
	if got, want := srv.gotReq.GetMaterializedViewName(), "projects/proj/instances/instance/materializedViews/my-mv"; got != want {
		t.Errorf("ReadRowsRequest.MaterializedViewName = %q, want %q", got, want)
	}
	if got := srv.gotReq.GetTableName(); got != "" {
		t.Errorf("ReadRowsRequest.TableName = %q, want empty", got)
	}
	if got := srv.gotReq.GetAuthorizedViewName(); got != "" {
		t.Errorf("ReadRowsRequest.AuthorizedViewName = %q, want empty", got)
	}
	if got, want := srv.gotReq.GetAppProfileId(), "mv-profile"; got != want {
		t.Errorf("ReadRowsRequest.AppProfileId = %q, want %q", got, want)
	}
	if got, want := srv.gotReq.GetRowsLimit(), int64(1); got != want {
		t.Errorf("ReadRowsRequest.RowsLimit = %d, want %d", got, want)
	}
	if got := srv.gotReq.GetReversed(); !got {
		t.Errorf("ReadRowsRequest.Reversed = %t, want true", got)
	}
	if got, want := srv.gotReq.GetRequestStatsView(), btpb.ReadRowsRequest_REQUEST_STATS_FULL; got != want {
		t.Errorf("ReadRowsRequest.RequestStatsView = %v, want %v", got, want)
	}
	if srv.gotReq.GetFilter() == nil {
		t.Errorf("ReadRowsRequest.Filter = nil, want non-nil filter")
	}
	if len(srv.gotReq.GetRows().GetRowRanges()) != 1 {
		t.Errorf("len(ReadRowsRequest.Rows.RowRanges) = %d, want 1", len(srv.gotReq.GetRows().GetRowRanges()))
	}
	for _, wantSubstr := range []string{"phone#1", "stats_summary:os_name", "android", "rows_returned_count: 1"} {
		if !strings.Contains(out.String(), wantSubstr) {
			t.Errorf("readRows() output = %q, want substring %q", out.String(), wantSubstr)
		}
	}
}

func TestReadRowsMaterializedViewError(t *testing.T) {
	srv := &fakeReadRowsServer{
		readErr: status.Error(codes.Unimplemented, "Reading from a DELETE FROM materialized view is not supported"),
	}
	client := setupTestBigtableClient(t, srv, bigtable.ClientConfig{})
	params, err := parseReadParams(nil, false)
	if err != nil {
		t.Fatalf("parseReadParams(nil, false) failed: %v", err)
	}

	var out bytes.Buffer
	err = readRows(t.Context(), client.OpenMaterializedView("delete-mv"), params, &out)
	if got, want := status.Code(err), codes.Unimplemented; got != want {
		t.Fatalf("readRows() status code = %v (err=%v), want %v", got, err, want)
	}
	if out.Len() != 0 {
		t.Errorf("readRows() wrote unexpected output on error: %q", out.String())
	}
}

func TestReadRowsMissingRequestedStats(t *testing.T) {
	srv := &fakeReadRowsServer{}
	client := setupTestBigtableClient(t, srv, bigtable.ClientConfig{})
	params, err := parseReadParams([]string{"include-stats=full"}, false)
	if err != nil {
		t.Fatalf("parseReadParams([include-stats=full], false) failed: %v", err)
	}

	var out bytes.Buffer
	if err := readRows(t.Context(), client.OpenMaterializedView("my-mv"), params, &out); err == nil {
		t.Fatal("readRows() succeeded when requested stats were omitted, want error")
	}
}
