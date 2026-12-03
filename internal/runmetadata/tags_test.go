package runmetadata

import "testing"

func TestParseTagString(t *testing.T) {
	tags := parseTagString("env:ci test.configuration.flavor:unit empty")

	if tags["env"] != "ci" {
		t.Fatalf("env tag = %q, want ci", tags["env"])
	}
	if tags["test.configuration.flavor"] != "unit" {
		t.Fatalf("test configuration tag = %q, want unit", tags["test.configuration.flavor"])
	}
	if _, ok := tags["empty"]; !ok {
		t.Fatal("expected key without value to be included")
	}

	commaTags := parseTagString("a:1,b:2")
	if commaTags["a"] != "1" || commaTags["b"] != "2" {
		t.Fatalf("comma tags = %#v, want a and b", commaTags)
	}
}

func TestCustomConfigurations(t *testing.T) {
	custom := CustomConfigurations("env:ci test.configuration.flavor:unit test.configuration.region:eu")
	if len(custom) != 2 || custom["flavor"] != "unit" || custom["region"] != "eu" {
		t.Fatalf("custom configurations = %#v, want flavor and region", custom)
	}
	if custom := CustomConfigurations("env:ci"); custom != nil {
		t.Fatalf("custom configurations = %#v, want nil without test.configuration tags", custom)
	}
}
