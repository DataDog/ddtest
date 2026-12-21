//dd:suite.unskippable

package integrations

import "testing"

//dd:test.no_auto_retry
//dd:test.prevent_failure_suppression
//dd:test.unskippable
func declarationHelperFixture(*testing.T) {}

func declarationUnmarkedHelperFixture(*testing.T) {}
