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

func TestBuildGuardrailWaveTemplateLineAlignedJoints(t *testing.T) {
	// Dense intermediate vertex at 2.5m must NOT create an extra post or split board.
	line := LocalLine{Points: [][3]float32{{0, 0, 0}, {2.5, 0, 0}, {6.5, 0, 0}}}
	sampling := &LineChainSampling{StartOffset: 0, Length: 6.5, IncludeEnd: true}
	boards, posts, err := buildGuardrailWaveTemplateLine(line, sampling, 4, 0.445, 4, 0, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(boards) != 2 {
		t.Fatalf("expected 2 boards (0->4, 4->6.5), got %d", len(boards))
	}
	if len(posts) != 3 {
		t.Fatalf("expected 3 posts (0, 4, 6.5), got %d", len(posts))
	}
	wantPostX := []float32{0, 4, 6.5}
	for i, wantX := range wantPostX {
		if math.Abs(float64(posts[i].Translation[0]-wantX)) > 1e-4 {
			t.Fatalf("post %d X = %v, want %v", i, posts[i].Translation[0], wantX)
		}
	}
	if math.Abs(float64(boards[0].Scale[0]-1.0)) > 1e-4 {
		t.Fatalf("first board scale[0] = %v, want 1.0", boards[0].Scale[0])
	}
	if math.Abs(float64(boards[1].Translation[0]-4.0)) > 1e-4 || math.Abs(float64(boards[1].Scale[0]-0.625)) > 1e-4 {
		t.Fatalf("second board = %+v, want start X=4 scale=0.625", boards[1])
	}

	// Mid-chain segment: upstream length 11m -> first post at local 1m, then 5m, then end 7m.
	seg := LocalLine{Points: [][3]float32{{0, 0, 0}, {7, 0, 0}}}
	segSampling := &LineChainSampling{StartOffset: 11, Length: 7, IncludeEnd: true}
	segBoards, segPosts, err := buildGuardrailWaveTemplateLine(seg, segSampling, 4, 0.445, 4, 0, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(segBoards) != 3 {
		t.Fatalf("expected 3 boards (0->1, 1->5, 5->7), got %d", len(segBoards))
	}
	if len(segPosts) != 3 {
		t.Fatalf("expected 3 posts (1, 5, 7), got %d", len(segPosts))
	}
	for i, wantX := range []float32{1, 5, 7} {
		if math.Abs(float64(segPosts[i].Translation[0]-wantX)) > 1e-4 {
			t.Fatalf("mid-chain post %d X = %v, want %v", i, segPosts[i].Translation[0], wantX)
		}
	}
	for i, wantStart := range []float32{0, 1, 5} {
		if math.Abs(float64(segBoards[i].Translation[0]-wantStart)) > 1e-4 {
			t.Fatalf("mid-chain board %d start X = %v, want %v", i, segBoards[i].Translation[0], wantStart)
		}
	}
}
