package cassandra

import "testing"

func TestValidateRestoreTarget(t *testing.T) {
 tests := []struct {
  name string
  backupExists bool
  targetExists bool
  wantErr bool
 }{
  {name: "backup and empty target", backupExists: true, targetExists: false, wantErr: false},
  {name: "missing backup", backupExists: false, targetExists: false, wantErr: true},
  {name: "existing target", backupExists: true, targetExists: true, wantErr: true},
  {name: "missing backup and existing target", backupExists: false, targetExists: true, wantErr: true},
 }
 for _, tt := range tests {
  t.Run(tt.name, func(t *testing.T) {
   err := validateRestoreTarget(tt.backupExists, tt.targetExists)
   if (err != nil) != tt.wantErr {
    t.Fatalf("validateRestoreTarget() error = %v, wantErr %v", err, tt.wantErr)
   }
  })
 }
}

func TestQuoteCQLIdentifier(t *testing.T) {
	cases := []struct {
		input string
		want  string
	}{
		{input: "metrics", want: "\"" + "metrics" + "\""},
		{input: "MixedCase", want: "\"" + "MixedCase" + "\""},
		{input: `odd"name`, want: `"odd""name"`},
		{input: `space name`, want: `"space name"`},
	}
	for _, tc := range cases {
		if got := quoteCQLIdentifier(tc.input); got != tc.want {
			t.Errorf("quoteCQLIdentifier(%q) = %q, want %q", tc.input, got, tc.want)
		}
	}
}

func TestConvertCassandraValue(t *testing.T) {
	tests := []struct {
		name string
		value any
		typ string
		want any
		wantErr bool
	}{
		{name: "float uses float32", value: "1.25", typ: "float", want: float32(1.25)},
		{name: "double uses float64", value: "1.25", typ: "double", want: float64(1.25)},
		{name: "int32 bounds", value: "2147483647", typ: "int", want: int32(2147483647)},
		{name: "int overflow", value: "2147483648", typ: "int", wantErr: true},
		{name: "tinyint bounds", value: "128", typ: "tinyint", wantErr: true},
		{name: "boolean numeric", value: "1", typ: "boolean", want: true},
		{name: "boolean invalid", value: "yes", typ: "boolean", wantErr: true},
		{name: "blob remains bytes", value: []byte{0, 255, 1}, typ: "blob", want: []byte{0, 255, 1}},
		{name: "nil preserved", value: nil, typ: "int", want: nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := convertCassandraValue(tt.value, tt.typ)
			if (err != nil) != tt.wantErr {
				t.Fatalf("convertCassandraValue() error = %v, wantErr %v", err, tt.wantErr)
			}
			if err != nil {
				return
			}
			switch want := tt.want.(type) {
			case []byte:
				gotBytes, ok := got.([]byte)
				if !ok || string(gotBytes) != string(want) {
					t.Fatalf("got %#v, want %#v", got, want)
				}
			default:
				if got != want {
					t.Fatalf("got (%T) %#v, want (%T) %#v", got, got, want, want)
				}
			}
		})
	}
}
