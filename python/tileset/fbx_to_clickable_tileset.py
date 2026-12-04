#!/usr/bin/env python3
"""Convert FBX objects carrying a MaxHandle custom property into a clickable 3D Tiles 1.0 tileset.

Run with Blender's bundled Python/API:
  blender --background --python fbx_to_clickable_tileset.py -- \
    input.fbx output_dir --id-prefix MODEL --origin-lon 120.123 --origin-lat 30.456 --origin-alt 0 --geohash-level 6

FBX object coordinates are interpreted as a local ENU frame: Blender X=east,
Y=north, Z=up, in meters. The generated tile transform places that frame at
(origin-lon, origin-lat, origin-alt). Meshes are exported in geohash batches;
each b3dm contains a batch-table row per object and a _BATCHID vertex attribute,
so Cesium exposes each object's id/max_handle/name/type independently on click.
"""
import argparse
import json
import math
import os
import re
import struct
import sys
import time
import traceback
from collections import Counter, defaultdict

import bpy
from mathutils import Matrix


def parse_args():
    argv = sys.argv[sys.argv.index("--") + 1:] if "--" in sys.argv else []
    parser = argparse.ArgumentParser(description="Convert FBX MaxHandle objects to clickable 3D Tiles")
    parser.add_argument("fbx_file", help="Input FBX file")
    parser.add_argument("output_dir", help="Output directory for tileset.json and content")
    parser.add_argument("--id-prefix", required=True, help="Prefix used to build id as prefix.max_handle")
    parser.add_argument("--origin-lon", required=True, type=float, help="Longitude of local ENU origin, degrees")
    parser.add_argument("--origin-lat", required=True, type=float, help="Latitude of local ENU origin, degrees")
    parser.add_argument("--origin-alt", type=float, default=0.0, help="Ellipsoid height of local ENU origin, meters (default: 0)")
    parser.add_argument("--geohash-level", required=True, type=int,
                        help="Geohash precision (1-12); groups output model files into geohash partitions")
    parser.add_argument("--root-geometric-error", type=float, default=500.0, help="Root tile geometricError; default 500")
    return parser.parse_args(argv)


def clear_scene():
    bpy.ops.object.select_all(action="SELECT")
    bpy.ops.object.delete(use_global=False)
    for datablocks in (bpy.data.meshes, bpy.data.curves, bpy.data.materials, bpy.data.cameras, bpy.data.lights):
        for datablock in list(datablocks):
            if datablock.users == 0:
                datablocks.remove(datablock)


def enu_gltf_to_ecef(lon_deg, lat_deg, height):
    """Column-major Cesium transform: glTF X=east, Y=up, Z=-north -> ECEF."""
    a = 6378137.0
    e2 = 6.69437999014e-3
    lon = math.radians(lon_deg)
    lat = math.radians(lat_deg)
    slon, clon = math.sin(lon), math.cos(lon)
    slat, clat = math.sin(lat), math.cos(lat)
    n = a / math.sqrt(1.0 - e2 * slat * slat)
    origin = ((n + height) * clat * clon,
              (n + height) * clat * slon,
              (n * (1.0 - e2) + height) * slat)
    east = (-slon, clon, 0.0)
    north = (-slat * clon, -slat * slon, clat)
    up = (clat * clon, clat * slon, slat)
    # Columns: glTF x -> east, glTF y -> up, glTF z -> -north, translation -> ECEF.
    c0, c1, c2 = east, up, tuple(-v for v in north)
    return [c0[0], c0[1], c0[2], 0.0,
            c1[0], c1[1], c1[2], 0.0,
            c2[0], c2[1], c2[2], 0.0,
            origin[0], origin[1], origin[2], 1.0]


def geohash_encode(lon, lat, precision):
    """Encode longitude/latitude as a standard base32 geohash."""
    alphabet = "0123456789bcdefghjkmnpqrstuvwxyz"
    lon_range = [-180.0, 180.0]
    lat_range = [-90.0, 90.0]
    even = True
    bits = 0
    value = 0
    result = []
    while len(result) < precision:
        interval = lon_range if even else lat_range
        coord = lon if even else lat
        midpoint = (interval[0] + interval[1]) * 0.5
        value <<= 1
        if coord >= midpoint:
            value |= 1
            interval[0] = midpoint
        else:
            interval[1] = midpoint
        even = not even
        bits += 1
        if bits == 5:
            result.append(alphabet[value])
            bits = 0
            value = 0
    return "".join(result)


def ecef_to_lon_lat(ecef):
    """Convert ECEF XYZ to geodetic longitude/latitude (degrees)."""
    a = 6378137.0
    e2 = 6.69437999014e-3
    x, y, z = ecef
    lon = math.atan2(y, x)
    p = math.hypot(x, y)
    lat = math.atan2(z, p * (1.0 - e2))
    for _ in range(8):
        sin_lat = math.sin(lat)
        n = a / math.sqrt(1.0 - e2 * sin_lat * sin_lat)
        height = p / max(abs(math.cos(lat)), 1e-15) - n
        lat = math.atan2(z, p * (1.0 - e2 * n / (n + height)))
    return math.degrees(lon), math.degrees(lat)


def local_gltf_to_ecef(point, lon_deg, lat_deg, height):
    """Apply the tileset's glTF-local-to-ECEF transform to a point."""
    transform = enu_gltf_to_ecef(lon_deg, lat_deg, height)
    x, y, z = point
    return (transform[0] * x + transform[4] * y + transform[8] * z + transform[12],
            transform[1] * x + transform[5] * y + transform[9] * z + transform[13],
            transform[2] * x + transform[6] * y + transform[10] * z + transform[14])


def enclosing_sphere(spheres):
    """Return a conservative sphere containing spheres in the same local frame."""
    low = [min(s[i] - s[3] for s in spheres) for i in range(3)]
    high = [max(s[i] + s[3] for s in spheres) for i in range(3)]
    center = [(low[i] + high[i]) * 0.5 for i in range(3)]
    radius = max(math.sqrt(sum((s[i] - center[i]) ** 2 for i in range(3))) + s[3] for s in spheres)
    return [center[0], center[1], center[2], max(radius, 0.01)]


def format_duration(seconds):
    seconds = max(0, int(seconds))
    hours, remainder = divmod(seconds, 3600)
    minutes, secs = divmod(remainder, 60)
    return f"{hours:02d}:{minutes:02d}:{secs:02d}"


def format_seconds(seconds):
    return f"{seconds:.3f}s"


def record_profile_totals(totals, profile):
    for stage, seconds in profile.items():
        if stage == "vertices":
            continue
        item = totals.setdefault(stage, {"seconds": 0.0, "calls": 0})
        item["seconds"] += seconds
        item["calls"] += 1


def print_profile_summary(title, totals):
    print(title, flush=True)
    total_stages = {"create_total", "prepare_total_with_selection"}
    details = {stage: item for stage, item in totals.items() if stage not in total_stages}
    total_seconds = sum(item["seconds"] for item in details.values())
    for stage, item in sorted(details.items(), key=lambda pair: pair[1]["seconds"], reverse=True):
        average = item["seconds"] / item["calls"] if item["calls"] else 0.0
        percent = item["seconds"] / total_seconds * 100.0 if total_seconds else 0.0
        print(
            f"    {stage}: total={format_seconds(item['seconds'])}, "
            f"calls={item['calls']}, avg={format_seconds(average)}, share={percent:.1f}%",
            flush=True,
        )
    for stage in ("create_total", "prepare_total_with_selection"):
        total = totals.get(stage)
        if total and total["calls"]:
            print(
                f"    {stage}: total={format_seconds(total['seconds'])}, "
                f"avg={format_seconds(total['seconds'] / total['calls'])}/model",
                flush=True,
            )


def padded_json_bytes(value):
    raw = json.dumps(value, ensure_ascii=False, separators=(",", ":")).encode("utf-8")
    # b3dm JSON sections are padded with spaces to an 8-byte boundary.
    return raw + b" " * ((-len(raw)) % 8)


def write_b3dm(glb_path, out_path, records):
    with open(glb_path, "rb") as f:
        glb = f.read()
    feature_json = padded_json_bytes({"BATCH_LENGTH": len(records)})
    batch_json = padded_json_bytes({
        "id": [record["id"] for record in records],
        "max_handle": [record["max_handle"] for record in records],
        "name": [record["name"] for record in records],
        "type": [record["type"] for record in records],
    })
    header_size = 28
    byte_length = header_size + len(feature_json) + len(batch_json) + len(glb)
    # b3dm header: magic plus six uint32 values (version, byteLength,
    # featureTableJSONByteLength, featureTableBinaryByteLength,
    # batchTableJSONByteLength, batchTableBinaryByteLength).
    header = struct.pack("<4s6I", b"b3dm", 1, byte_length,
                         len(feature_json), 0, len(batch_json), 0)
    with open(out_path, "wb") as f:
        f.write(header)
        f.write(feature_json)
        f.write(batch_json)
        f.write(glb)


def add_batch_ids_to_glb(glb_path, name_to_batch_id):
    """Add a per-vertex _BATCHID attribute to every exported object mesh."""
    with open(glb_path, "rb") as f:
        data = f.read()
    if data[:4] != b"glTF":
        raise ValueError("Blender did not produce a binary GLB")

    json_length = struct.unpack_from("<I", data, 12)[0]
    json_start = 20
    doc = json.loads(data[json_start:json_start + json_length].decode("utf-8").rstrip(" \0"))
    bin_header = json_start + json_length
    binary = bytearray()
    if bin_header + 8 <= len(data):
        bin_length, bin_type = struct.unpack_from("<II", data, bin_header)
        if bin_type == 0x004E4942:  # BIN\0
            binary.extend(data[bin_header + 8:bin_header + 8 + bin_length])

    doc.setdefault("bufferViews", [])
    doc.setdefault("accessors", [])
    doc.setdefault("buffers", [{"byteLength": len(binary)}])
    encountered = set()
    added = 0
    for node in doc.get("nodes", []):
        mesh_index = node.get("mesh")
        node_name = node.get("name", "")
        if mesh_index is None or node_name not in name_to_batch_id:
            continue
        batch_id = name_to_batch_id[node_name]
        encountered.add(node_name)
        for primitive in doc["meshes"][mesh_index].get("primitives", []):
            position_index = primitive.get("attributes", {}).get("POSITION")
            if position_index is None:
                continue
            vertex_count = doc["accessors"][position_index]["count"]
            while len(binary) % 4:
                binary.append(0)
            byte_offset = len(binary)
            binary.extend(struct.pack("<I", batch_id) * vertex_count)
            view_index = len(doc["bufferViews"])
            doc["bufferViews"].append({
                "buffer": 0,
                "byteOffset": byte_offset,
                "byteLength": vertex_count * 4,
                "target": 34962,
            })
            accessor_index = len(doc["accessors"])
            doc["accessors"].append({
                "bufferView": view_index,
                "componentType": 5125,
                "count": vertex_count,
                "type": "SCALAR",
                "min": [batch_id],
                "max": [batch_id],
            })
            primitive.setdefault("attributes", {})["_BATCHID"] = accessor_index
            added += 1

    missing = set(name_to_batch_id) - encountered
    if missing:
        raise RuntimeError("Could not match exported GLB nodes to source objects: " + ", ".join(sorted(missing)[:10]))
    if added == 0:
        raise RuntimeError("No mesh primitives received a _BATCHID attribute")

    doc["buffers"][0]["byteLength"] = len(binary)
    json_bytes = json.dumps(doc, ensure_ascii=False, separators=(",", ":")).encode("utf-8")
    json_bytes += b" " * ((-len(json_bytes)) % 4)
    while len(binary) % 4:
        binary.append(0)
    total_length = 12 + 8 + len(json_bytes) + 8 + len(binary)
    with open(glb_path, "wb") as f:
        f.write(struct.pack("<4sII", b"glTF", 2, total_length))
        f.write(struct.pack("<II", len(json_bytes), 0x4E4F534A))
        f.write(json_bytes)
        f.write(struct.pack("<II", len(binary), 0x004E4942))
        f.write(binary)


def mat4_from_node(node):
    if "matrix" in node:
        vals = node["matrix"]
        return Matrix((vals[0:4], vals[4:8], vals[8:12], vals[12:16])).transposed()
    t = node.get("translation", (0, 0, 0))
    r = node.get("rotation", (0, 0, 0, 1))
    s = node.get("scale", (1, 1, 1))
    from mathutils import Quaternion, Vector
    return Matrix.Translation(Vector(t)) @ Quaternion((r[3], r[0], r[1], r[2])).to_matrix().to_4x4() @ Matrix.Diagonal((s[0], s[1], s[2], 1.0))


def glb_bounding_sphere(glb_path):
    """Read POSITION accessor bounds and node transforms to bound an exported GLB."""
    with open(glb_path, "rb") as f:
        data = f.read()
    if data[:4] != b"glTF":
        raise ValueError("Blender did not produce a binary GLB")
    json_len = struct.unpack_from("<I", data, 12)[0]
    doc = json.loads(data[20:20 + json_len].decode("utf-8").rstrip(" \0"))
    accessors = doc.get("accessors", [])
    meshes = doc.get("meshes", [])
    nodes = doc.get("nodes", [])
    scene_index = doc.get("scene", 0)
    scene = doc.get("scenes", [{}])[scene_index]
    points = []

    def visit(node_index, parent):
        node = nodes[node_index]
        world = parent @ mat4_from_node(node)
        mesh_index = node.get("mesh")
        if mesh_index is not None:
            for primitive in meshes[mesh_index].get("primitives", []):
                accessor_index = primitive.get("attributes", {}).get("POSITION")
                if accessor_index is None:
                    continue
                acc = accessors[accessor_index]
                lo, hi = acc.get("min"), acc.get("max")
                if lo is None or hi is None:
                    continue
                for x in (lo[0], hi[0]):
                    for y in (lo[1], hi[1]):
                        for z in (lo[2], hi[2]):
                            p = world @ __import__("mathutils").Vector((x, y, z, 1.0))
                            points.append((p.x, p.y, p.z))
        for child in node.get("children", []):
            visit(child, world)

    for root_node in scene.get("nodes", []):
        visit(root_node, Matrix.Identity(4))
    if not points:
        return [0.0, 0.0, 0.0, 1.0]
    mins = [min(p[i] for p in points) for i in range(3)]
    maxs = [max(p[i] for p in points) for i in range(3)]
    center = [(mins[i] + maxs[i]) * 0.5 for i in range(3)]
    radius = max(math.sqrt(sum((p[i] - center[i]) ** 2 for i in range(3))) for p in points)
    return [center[0], center[1], center[2], max(radius, 0.01)]


def safe_filename(value):
    value = re.sub(r"[^A-Za-z0-9_.-]+", "_", value).strip("._")
    return value[:100] or "feature"


def create_baked_object(source_obj, temp_name):
    """Bake evaluated world geometry and return per-step timings for one object."""
    profile = {}
    total_started = time.perf_counter()

    started = time.perf_counter()
    depsgraph = bpy.context.evaluated_depsgraph_get()
    profile["depsgraph_get"] = time.perf_counter() - started

    started = time.perf_counter()
    evaluated = source_obj.evaluated_get(depsgraph)
    profile["evaluated_get"] = time.perf_counter() - started

    started = time.perf_counter()
    evaluated_mesh = evaluated.to_mesh(preserve_all_data_layers=True, depsgraph=depsgraph)
    profile["to_mesh_evaluate"] = time.perf_counter() - started
    temp_obj = None
    mesh = None
    try:
        started = time.perf_counter()
        mesh = evaluated_mesh.copy()
        profile["mesh_copy"] = time.perf_counter() - started
        profile["vertices"] = len(mesh.vertices)

        started = time.perf_counter()
        mesh.transform(source_obj.matrix_world)
        profile["mesh_transform"] = time.perf_counter() - started

        started = time.perf_counter()
        temp_obj = bpy.data.objects.new(temp_name, mesh)
        profile["object_create"] = time.perf_counter() - started

        started = time.perf_counter()
        bpy.context.scene.collection.objects.link(temp_obj)
        profile["object_link"] = time.perf_counter() - started

        started = time.perf_counter()
        for material in source_obj.data.materials:
            temp_obj.data.materials.append(material)
        profile["material_slots"] = time.perf_counter() - started
    finally:
        started = time.perf_counter()
        evaluated.to_mesh_clear()
        profile["to_mesh_clear"] = time.perf_counter() - started
        profile["create_total"] = time.perf_counter() - total_started

    return temp_obj, profile


def object_geohash_center(obj, lon_deg, lat_deg, height):
    """Find the evaluated world-space bounds center and return its geodetic location."""
    from mathutils import Vector
    depsgraph = bpy.context.evaluated_depsgraph_get()
    evaluated = obj.evaluated_get(depsgraph)
    corners = [evaluated.matrix_world @ Vector(corner) for corner in evaluated.bound_box]
    center = sum(corners, Vector((0.0, 0.0, 0.0))) / len(corners) if corners else obj.matrix_world.translation
    # Blender source coordinates are X=east, Y=north, Z=up; glTF is X=east, Y=up, Z=-north.
    gltf_center = (center.x, center.z, -center.y)
    ecef_center = local_gltf_to_ecef(gltf_center, lon_deg, lat_deg, height)
    return ecef_to_lon_lat(ecef_center)


def main():
    args = parse_args()
    run_started = time.perf_counter()
    startup_timings = {}
    fbx_path = os.path.abspath(args.fbx_file)
    out_dir = os.path.abspath(args.output_dir)
    if not os.path.isfile(fbx_path):
        raise FileNotFoundError("FBX file not found: " + fbx_path)
    if not args.id_prefix.strip():
        raise ValueError("--id-prefix cannot be empty")
    if not 1 <= args.geohash_level <= 12:
        raise ValueError("--geohash-level must be between 1 and 12")
    if not (-180.0 <= args.origin_lon <= 180.0 and -90.0 <= args.origin_lat <= 90.0):
        raise ValueError("Origin longitude/latitude are out of range")
    os.makedirs(out_dir, exist_ok=True)
    content_dir = os.path.join(out_dir, "tiles")
    os.makedirs(content_dir, exist_ok=True)

    import_started = time.perf_counter()
    clear_scene()
    print("Importing FBX:", fbx_path, flush=True)
    bpy.ops.import_scene.fbx(filepath=fbx_path)
    startup_timings["clear_scene_and_fbx_import"] = time.perf_counter() - import_started
    print(
        f"FBX 导入完成，用时 {format_duration(startup_timings['clear_scene_and_fbx_import'])}",
        flush=True,
    )

    collect_started = time.perf_counter()
    objects = [obj for obj in bpy.data.objects if obj.type == "MESH" and "MaxHandle" in obj]
    if not objects:
        raise RuntimeError("No mesh objects with a MaxHandle custom property were found")

    records = []
    for obj in objects:
        handle = str(obj["MaxHandle"])
        records.append((handle, obj.name, obj.type, obj))
    ids = [args.id_prefix + "." + row[0] for row in records]
    duplicate_ids = [key for key, count in Counter(ids).items() if count > 1]
    if duplicate_ids:
        raise RuntimeError("MaxHandle values must be unique to build unique feature ids. Duplicates: " + ", ".join(duplicate_ids[:20]))
    records.sort(key=lambda row: (0, int(row[0])) if row[0].lstrip("+-").isdigit() else (1, row[0]))
    startup_timings["collect_validate_sort"] = time.perf_counter() - collect_started
    print(
        f"已识别并排序 {len(records)} 个 MaxHandle 网格，用时 "
        f"{format_seconds(startup_timings['collect_validate_sort'])}",
        flush=True,
    )

    geohash_started = time.perf_counter()
    geohash_groups = defaultdict(list)
    hash_progress_step = max(1, math.ceil(len(records) / 20))
    for index, (handle, name, object_type, obj) in enumerate(records, 1):
        center_lon, center_lat = object_geohash_center(
            obj, args.origin_lon, args.origin_lat, args.origin_alt)
        geohash = geohash_encode(center_lon, center_lat, args.geohash_level)
        geohash_groups[geohash].append({
            "id": args.id_prefix + "." + handle,
            "max_handle": handle,
            "name": name,
            "type": object_type,
            "source_obj": obj,
        })
        if index % hash_progress_step == 0 or index == len(records):
            elapsed = time.perf_counter() - geohash_started
            rate = index / elapsed if elapsed > 0 else 0.0
            print(
                f"  geohash 分配: {index}/{len(records)} ({index / len(records):.0%})，"
                f"已用时 {format_duration(elapsed)}，速度 {rate:.1f} 个/秒",
                flush=True,
            )
    startup_timings["geohash_assignment"] = time.perf_counter() - geohash_started
    print(
        f"准备完成：{len(records)} 个模型分到 {len(geohash_groups)} 个 geohash，"
        f"geohash 计算用时 {format_seconds(startup_timings['geohash_assignment'])}",
        flush=True,
    )

    # Deselect the imported scene once. Repeating this over thousands of objects
    # for every feature made the original per-object exporter quadratic.
    bpy.ops.object.select_all(action="DESELECT")
    partition_tiles = []
    all_spheres = []
    total_groups = len(geohash_groups)
    total_started = run_started
    completed_models = 0
    for group_index, geohash in enumerate(sorted(geohash_groups), 1):
        group_records = geohash_groups[geohash]
        group_started = time.perf_counter()
        group_size = len(group_records)
        print(
            f"\n[geohash {group_index}/{total_groups}] {geohash}: "
            f"开始处理 {group_size} 个模型；总体已完成 {completed_models}/{len(records)}",
            flush=True,
        )
        glb_path = os.path.join(content_dir, geohash + ".glb")
        b3dm_path = os.path.join(content_dir, geohash + ".b3dm")
        temp_objects = []
        name_to_batch_id = {}
        group_profile_totals = {}
        slow_models = []
        try:
            prepare_started = time.perf_counter()
            progress_step = max(1, math.ceil(group_size / 20))
            interval_started = prepare_started
            interval_first = 1
            interval_totals = {}
            for batch_id, record in enumerate(group_records):
                temp_name = f"__tileset_feature_{batch_id:06d}__"
                temp_obj, profile = create_baked_object(record["source_obj"], temp_name)
                temp_objects.append(temp_obj)
                select_started = time.perf_counter()
                temp_obj.select_set(True)
                name_to_batch_id[temp_obj.name] = batch_id
                profile["select_and_batch_map"] = time.perf_counter() - select_started
                profile["prepare_total_with_selection"] = profile["create_total"] + profile["select_and_batch_map"]
                record_profile_totals(group_profile_totals, profile)
                slow_models.append({"name": record["name"], "total": profile["prepare_total_with_selection"], "profile": profile})
                record_profile_totals(interval_totals, profile)
                prepared = batch_id + 1
                if prepared % progress_step == 0 or prepared == group_size:
                    prepare_elapsed = time.perf_counter() - prepare_started
                    prepare_rate = prepared / prepare_elapsed if prepare_elapsed > 0 else 0.0
                    interval_elapsed = time.perf_counter() - interval_started
                    stage_times = {
                        stage: item["seconds"]
                        for stage, item in interval_totals.items()
                        if stage not in ("create_total", "prepare_total_with_selection")
                    }
                    stage_times["unattributed"] = max(0.0, interval_elapsed - sum(stage_times.values()))
                    detail = ", ".join(
                        f"{stage}={seconds:.3f}s ({seconds / interval_elapsed:.1%})"
                        for stage, seconds in sorted(stage_times.items(), key=lambda pair: -pair[1])
                    )
                    print(
                        f"  准备模型: {prepared}/{group_size} ({prepared / group_size:.0%})，"
                        f"阶段用时 {format_duration(prepare_elapsed)}，速度 {prepare_rate:.1f} 个/秒",
                        flush=True,
                    )
                    print(
                        f"    本段模型 {interval_first}-{prepared}，墙钟 {interval_elapsed:.3f}s | {detail}",
                        flush=True,
                    )
                    interval_totals.clear()
                    interval_first = prepared + 1
                    interval_started = time.perf_counter()

            bpy.context.view_layer.objects.active = temp_objects[0]
            print("  开始导出 GLB...", flush=True)
            export_started = time.perf_counter()
            bpy.ops.export_scene.gltf(
                filepath=glb_path,
                export_format="GLB",
                use_selection=True,
                export_apply=True,
                export_yup=True,
                export_animations=False,
                export_cameras=False,
                export_lights=False,
            )
            export_elapsed = time.perf_counter() - export_started
            print(f"  GLB 导出完成，用时 {format_seconds(export_elapsed)}", flush=True)

            batch_started = time.perf_counter()
            add_batch_ids_to_glb(glb_path, name_to_batch_id)
            batch_elapsed = time.perf_counter() - batch_started
            print(f"  写入 _BATCHID 完成，用时 {format_seconds(batch_elapsed)}", flush=True)

            sphere_started = time.perf_counter()
            sphere = glb_bounding_sphere(glb_path)
            sphere_elapsed = time.perf_counter() - sphere_started
            print(f"  计算包围球完成，用时 {format_seconds(sphere_elapsed)}", flush=True)

            package_started = time.perf_counter()
            write_b3dm(glb_path, b3dm_path, group_records)
            write_elapsed = time.perf_counter() - package_started
            os.remove(glb_path)
            print(f"  B3DM 写入和临时 GLB 清理完成，用时 {format_seconds(write_elapsed)}", flush=True)
        finally:
            cleanup_started = time.perf_counter()
            for temp_obj in temp_objects:
                mesh = temp_obj.data if temp_obj.type == "MESH" else None
                bpy.data.objects.remove(temp_obj, do_unlink=True)
                if mesh is not None and mesh.users == 0:
                    bpy.data.meshes.remove(mesh)
            cleanup_elapsed = time.perf_counter() - cleanup_started
            if temp_objects:
                print(f"  临时 Blender 对象清理完成，用时 {format_seconds(cleanup_elapsed)}", flush=True)

        print_profile_summary("  模型准备分项统计（按累计耗时排序）:", group_profile_totals)
        for slow in sorted(slow_models, key=lambda item: item["total"], reverse=True)[:5]:
            profile = slow["profile"]
            print(
                f"    慢模型: {slow['name']}，总计 {format_seconds(slow['total'])}，"
                f"顶点 {profile['vertices']}，depsgraph_get={format_seconds(profile['depsgraph_get'])}，"
                f"evaluated_get={format_seconds(profile['evaluated_get'])}，to_mesh={format_seconds(profile['to_mesh_evaluate'])}，"
                f"复制={format_seconds(profile['mesh_copy'])}，变换={format_seconds(profile['mesh_transform'])}，"
                f"选择={format_seconds(profile['select_and_batch_map'])}",
                flush=True,
            )

        all_spheres.append(sphere)
        completed_models += group_size
        group_elapsed = time.perf_counter() - group_started
        total_elapsed = time.perf_counter() - total_started
        overall_rate = completed_models / total_elapsed if total_elapsed > 0 else 0.0
        remaining_models = len(records) - completed_models
        eta = remaining_models / overall_rate if overall_rate > 0 else 0.0
        print(
            f"[geohash {group_index}/{total_groups}] {geohash} 完成："
            f"本片用时 {format_duration(group_elapsed)}；"
            f"总体进度 {completed_models}/{len(records)} ({completed_models / len(records):.1%})；"
            f"累计 {format_duration(total_elapsed)}，预计剩余 {format_duration(eta)}",
            flush=True,
        )
        partition_tiles.append({
            "boundingVolume": {"sphere": sphere},
            "geometricError": 0,
            "content": {"uri": "tiles/" + geohash + ".b3dm"},
        })

    root_sphere = enclosing_sphere(all_spheres)
    tileset = {
        "asset": {"version": "1.0"},
        "geometricError": args.root_geometric_error,
        "root": {
            "boundingVolume": {"sphere": root_sphere},
            "geometricError": args.root_geometric_error,
            "refine": "ADD",
            "transform": enu_gltf_to_ecef(args.origin_lon, args.origin_lat, args.origin_alt),
            "children": partition_tiles,
        },
    }
    tileset_path = os.path.join(out_dir, "tileset.json")
    with open(tileset_path, "w", encoding="utf-8") as f:
        json.dump(tileset, f, ensure_ascii=False, indent=2)
        f.write("\n")
    print(f"\nDone: {len(records)} clickable features in {len(partition_tiles)} geohash partitions", flush=True)
    print("Tileset:", tileset_path, flush=True)
    print("Feature properties: id, max_handle, name, type", flush=True)
    print("全流程阶段耗时:", flush=True)
    for phase, seconds in startup_timings.items():
        print(f"  {phase}: {format_seconds(seconds)}", flush=True)
    print(f"  export_and_pack_all_geohashes: {format_seconds(time.perf_counter() - total_started - sum(startup_timings.values()))}", flush=True)
    print(f"  total: {format_duration(time.perf_counter() - run_started)}", flush=True)


if __name__ == "__main__":
    try:
        main()
    except Exception:
        traceback.print_exc()
        sys.exit(1)
