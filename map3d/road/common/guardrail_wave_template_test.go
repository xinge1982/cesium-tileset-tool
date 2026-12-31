package common

import (
	"math"
	"testing"
)

func TestGuardrailTemplateJointPostAtCorner(t *testing.T) {
	const length, baseHeight, rearZ = 4, .445, -.0015
	// The incoming board rises by one metre and the next board turns toward +Z.
	previous := GuardrailTemplateSegments([3]float32{0, 0, 0}, [3]float32{3, 1, 0}, baseHeight, length)[0]
	next := GuardrailTemplateSegments([3]float32{3, 1, 0}, [3]float32{3, 2, 2}, baseHeight, length)[0]
	post, ok := guardrailTemplateJointPost(previous, next, length, baseHeight, rearZ)
	if !ok {
		t.Fatal("missing post at the corner joint")
	}
	want := [3]float32{3 - rearZ, 1, 0}
	for axis := range want {
		if math.Abs(float64(post.Translation[axis]-want[axis])) > 1e-6 {
			t.Fatalf("post translation %v, want %v", post.Translation, want)
		}
	}
	if post.Rotation[0] != 0 || post.Rotation[2] != 0 || post.Scale != ([3]float32{1, 1, 1}) {
		t.Fatalf("post must stay upright at its authored scale: %+v", post)
	}
	rear := rotateVec3(post.Rotation, [3]float32{0, 0, -1})
	if math.Abs(float64(rear[0]-1)) > 1e-6 {
		t.Fatalf("post rear direction %v, want +X", rear)
	}

	next.Translation[1] += .1
	if _, ok := guardrailTemplateJointPost(previous, next, length, baseHeight, rearZ); ok {
		t.Fatal("placed a post across a gap")
	}
}

func TestGuardrailTemplateSupportPost(t *testing.T) {
	support := instancedTransform{
		Translation: [3]float32{4, 0.5, 0},
		Rotation:    quaternionFromForward([3]float32{1, 0, 0}),
		Scale:       [3]float32{1, 1, 1},
	}
	post := guardrailTemplateSupportPost(support, false, -0.05)
	if math.Abs(float64(post.Translation[2]-(-0.05))) > 1e-6 {
		t.Fatalf("expected rearZ shift -0.05 on +Z, got %v", post.Translation)
	}
	if post.Rotation[0] != 0 || post.Rotation[2] != 0 {
		t.Fatalf("post must stay upright: %+v", post)
	}
	fwd := rotateVec3(post.Rotation, [3]float32{1, 0, 0})
	if math.Abs(float64(fwd[0]-1)) > 1e-6 || math.Abs(float64(fwd[2])) > 1e-6 {
		t.Fatalf("post +X direction %v, want +X", fwd)
	}

	reversed := guardrailTemplateSupportPost(support, true, -0.05)
	if math.Abs(float64(reversed.Translation[2]-0.05)) > 1e-6 {
		t.Fatalf("expected reversed rearZ shift +0.05 on Z, got %v", reversed.Translation)
	}
	revFwd := rotateVec3(reversed.Rotation, [3]float32{1, 0, 0})
	if math.Abs(float64(revFwd[0]-(-1))) > 1e-6 || math.Abs(float64(revFwd[2])) > 1e-6 {
		t.Fatalf("reversed post +X direction %v, want -X", revFwd)
	}
}
