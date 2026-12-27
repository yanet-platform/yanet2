package acl_test

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/yanet-platform/yanet2/common/go/xcfg"
	acl "github.com/yanet-platform/yanet2/modules/acl/controlplane"
	"github.com/yanet-platform/yanet2/modules/acl/controlplane/aclshm"
)

// Test_Config_Classifier verifies that existing configurations keep RFC
// and an unknown classifier fails at its YAML field.
func Test_Config_Classifier(t *testing.T) {
	cases := []struct {
		name       string
		classifier string
		want       aclshm.Classifier
	}{
		{name: "omitted", want: aclshm.ClassifierRFC},
		{name: "RFC tables", classifier: "rfc", want: aclshm.ClassifierRFC},
		{name: "decision graph", classifier: "dag", want: aclshm.ClassifierDAG},
		{name: "fieldmark", classifier: "fieldmark", want: aclshm.ClassifierFieldmark},
		{name: "unknown classifier", classifier: "unknown"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			document := "instance_id: 0"
			if tc.classifier != "" {
				document += "\nclassifier: " + tc.classifier
			}
			config := acl.DefaultConfig()
			err := xcfg.Decode([]byte(document), config)
			if tc.want == "" {
				var pathError *xcfg.PathError
				require.ErrorAs(t, err, &pathError)
				require.Equal(t, "classifier", pathError.Path)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.want, config.Classifier)
		})
	}
}
