package kubernetes

import (
	"errors"
	"fmt"

	"github.com/radiation/coyote-ci/backend/internal/domain"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
)

var errPodEvidenceUnavailable = errors.New("admitted build Pod resource evidence unavailable")

func verifyPodResources(pod *corev1.Pod, expected *domain.ExecutionResources) error {
	if expected == nil {
		return nil
	}
	if !expected.Valid() {
		return errors.New("invalid durable execution resource snapshot")
	}
	if pod == nil {
		return errPodEvidenceUnavailable
	}
	cpu := resource.NewMilliQuantity(expected.CPUMillis, resource.DecimalSI)
	memory := resource.NewQuantity(expected.MemoryMiB*1024*1024, resource.BinarySI)
	for _, container := range pod.Spec.Containers {
		if container.Name != "build" {
			continue
		}
		for _, field := range []struct {
			name string
			list corev1.ResourceList
		}{{"requests", container.Resources.Requests}, {"limits", container.Resources.Limits}} {
			if field.list.Cpu().Cmp(*cpu) != 0 || field.list.Memory().Cmp(*memory) != 0 {
				return fmt.Errorf("resource profile %q: admitted build container %s cpu=%s memory=%s; expected cpu=%s memory=%s", expected.Profile, field.name, field.list.Cpu(), field.list.Memory(), cpu, memory)
			}
		}
		return nil
	}
	return fmt.Errorf("resource profile %q: admitted Pod has no build container", expected.Profile)
}
