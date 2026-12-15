#!/usr/bin/env python3
r"""将包含 MaxHandle 的 FBX 转为可点击的 3D Tiles 1.1。

环境与依赖（Windows PowerShell，使用 Blender 5.0.1 的便携版路径举例）
  $blender = 'D:\share\tools\blender-5.0.1-windows-x64\blender.exe'
  $python = Join-Path (Split-Path $blender) '5.0\python\bin\python.exe'
  & $python -m ensurepip --upgrade
  & $python -m pip install --only-binary=:all: pyproj
  & $blender --background --python-exit-code 1 --python-expr "import bpy, mathutils, numpy, pyproj; print(pyproj.CRS.from_epsg(4550).name)"

bpy、mathutils 和 NumPy 由该 Blender 环境提供。额外安装 pyproj 用于
坐标转换。请按实际安装位置修改路径，使用 Blender 的 Python 安装。

调用示例（PowerShell，在脚本所在目录运行，替换 FBX 路径及投影原点）
  & $blender --background --python-exit-code 1 --python '.\fbx_to_clickable_tileset_lod(1).py' -- '.\input.fbx' '.\output_tileset' --id-start 81000000000 --feature-prefix 'tunnel.' --srid 4550 --source-origin 383422.5663 3445486.112 --origin-alt 0 --geohash-level 7 --lod-radius-m 5 --lod3-distance-m 500

--source-origin 是 FBX 局部 (0, 0) 在 --srid 指定坐标系中的位置。
EPSG:4550 按东、北坐标输入。若 FBX 的本地 X、Y 对应北、东，另加
--swap-source-xy，原点输入仍按东、北顺序。--origin-alt 是局部 Z=0
对应的椭球高，单位为米，默认 0。

输出包括 tileset.json、GLB 瓦片和 features.csv。CSV 的 id 是
--id-start 加 MaxHandle 得到的数值。featureId 是前缀直接拼接数值
ID 的结果，与 Cesium 拾取时 getProperty("id") 返回的值对应。
如需点号分隔，请把点号写在前缀内。省略前缀时，瓦片 id 仍为数值。
LOD2 收录半径达到 --lod-radius-m 的大单体，LOD3 收录其余小件。
--lod3-distance-m 控制以每片近景瓦片包围盒中心为基准的加载范围。

自定义单体属性：可重复追加 --feature-field 'object_key={type}:{id}'
或 --feature-field 'display_name={name} [{max_handle}]'。
模板可引用现有 CSV 列。{id} 是数值 ID，{featureId} 是瓦片拾取 ID。
生成的字符串同时写入 GLB 和 features.csv，字段名不得覆盖现有列。
"""
import argparse
import csv
import hashlib
import json
import tempfile
import math
import os
import re
import struct
import sys
import time
import traceback
from collections import Counter, defaultdict
from string import Formatter

import bpy
from mathutils import Matrix


def parse_args():
    argv = sys.argv[sys.argv.index("--") + 1:] if "--" in sys.argv else []
    parser = argparse.ArgumentParser(description="Convert FBX MaxHandle objects to clickable 3D Tiles")
    parser.add_argument("fbx_file", help="Input FBX file")
    parser.add_argument("output_dir", help="Output directory for tileset.json and content")
    parser.add_argument("--feature-field", action="append", default=[], metavar="NAME=TEMPLATE",
                        help="Add a string property to GLB and CSV; repeat for multiple fields")
    parser.add_argument("--feature-prefix", default="",
                        help="Literal prefix for the tileset feature id, e.g. tunnel.")
    parser.add_argument("--id-start", required=True, type=int,
                        help="Integer base value: id = id_start + MaxHandle")
    parser.add_argument("--srid", required=True, type=int, help="Source EPSG code of the imported FBX XY coordinates")
    parser.add_argument("--source-origin", required=True, type=float, nargs=2, metavar=("X", "Y"),
                        help="Source CRS coordinates of FBX local (0, 0); also derive the WGS84 tileset anchor")
    parser.add_argument("--swap-source-xy", action="store_true",
                        help="Interpret FBX X as northing/latitude and Y as easting/longitude")
    parser.add_argument("--origin-alt", type=float, default=0.0, help="Ellipsoid height of local ENU origin, meters (default: 0)")
    parser.add_argument("--geohash-level", required=True, type=int,
                        help="Geohash precision (1-12); groups output model files into geohash partitions")
    parser.add_argument("--min-view-distance", type=float, default=500.0,
                        help="Minimum reference refinement distance in meters (default: 500)")
    parser.add_argument("--lod-radius-m", type=float, default=5.0,
                        help="Objects with a bounds radius below this threshold go to LOD3 (default: 5 m)")
    parser.add_argument("--lod3-distance-m", type=float, default=500.0,
                        help="LOD3 is requested inside this radius around each detail tile center (default: 500 m)")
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


def bounding_box(minimum, maximum):
    """Build a 3D Tiles box in the tile-local Z-up frame."""
    center = [(lo + hi) * 0.5 for lo, hi in zip(minimum, maximum)]
    # Pad every axis by 1 cm, including flat geometry.
    east, north, up = [(hi - lo) * 0.5 + 0.01 for lo, hi in zip(minimum, maximum)]
    return center + [east, 0.0, 0.0, 0.0, north, 0.0, 0.0, 0.0, up]


def format_duration(seconds):
    seconds = max(0, int(seconds))
    hours, remainder = divmod(seconds, 3600)
    minutes, secs = divmod(remainder, 60)
    return f"{hours:02d}:{minutes:02d}:{secs:02d}"


def format_seconds(seconds):
    return f"{seconds:.3f}s"


FEATURE_COLUMNS = (
        "id", "max_handle", "name", "type", "geohash",
        "tile_uri", "batch_id", "center_lon", "center_lat", "center_height", "lod", "radius_m", "featureId",
    )

def parse_feature_fields(rules):
    """Validate and compile literal text and simple field placeholders."""
    fields = {}
    reserved = set(FEATURE_COLUMNS) | {"source_obj"}
    for rule in rules:
        name, separator, template = rule.partition("=")
        if not separator or not template or not re.fullmatch(r"[A-Za-z_][A-Za-z0-9_]*", name):
            raise ValueError(f"Invalid --feature-field {rule!r}; expected NAME=TEMPLATE")
        if name in reserved or name in fields:
            raise ValueError(f"Duplicate or reserved --feature-field name: {name!r}")
        try:
            parts = tuple(Formatter().parse(template))
        except ValueError as exc:
            raise ValueError(f"Invalid template for {name!r}: {exc}") from exc
        for _, field, spec, conversion in parts:
            if field is not None and (field not in FEATURE_COLUMNS or spec or conversion):
                raise ValueError(f"Invalid placeholder {field!r} in {name!r}; use a plain CSV field name")
        fields[name] = parts
    return fields


def write_features_csv(path, geohash_groups, custom_fields):
    """Write one row per GLB property-table entry in tile export order."""
    columns = FEATURE_COLUMNS + tuple(custom_fields)
    with tempfile.TemporaryDirectory(prefix="features-", dir=os.path.dirname(path)) as temp_dir:
        temp_path = os.path.join(temp_dir, os.path.basename(path))
        with open(temp_path, "w", encoding="utf-8-sig", newline="") as stream:
            writer = csv.writer(stream)
            writer.writerow(columns)
            for geohash, lod in sorted(geohash_groups):
                tile_uri = lod_tile_uri(geohash, lod)
                for batch_id, record in enumerate(geohash_groups[geohash, lod]):
                    writer.writerow((
                        record["id"], record["max_handle"], record["name"], record["type"],
                        geohash, tile_uri, batch_id,
                        record["center_lon"], record["center_lat"], record["center_height"],
                        lod, record["radius_m"],
                        record["featureId"],
                        *(record[name] for name in custom_fields),
                    ))
        os.replace(temp_path, path)


def write_glb(glb_path, doc, binary):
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


def optimize_tile_glb(path, name_to_batch_id, projection, records, custom_fields):
    """Merge static triangles per material and vertex layout in glTF world space."""
    import numpy as np

    with open(path, "rb") as stream:
        header = stream.read(20)
        if header[:4] != b"glTF":
            raise ValueError("Expected a Blender GLB")
        doc = json.loads(stream.read(struct.unpack_from("<I", header, 12)[0]))
        bin_size, bin_type = struct.unpack("<II", stream.read(8))
        if bin_type != 0x004E4942:
            raise ValueError("Expected a GLB BIN chunk")
        source = stream.read(bin_size)

    accessors = doc["accessors"]
    views = doc["bufferViews"]
    widths = {"SCALAR": 1, "VEC2": 2, "VEC3": 3, "VEC4": 4}
    dtypes = {5120: "i1", 5121: "u1", 5122: "<i2", 5123: "<u2", 5125: "<u4", 5126: "<f4"}

    def read_accessor(index):
        info = accessors[index]
        if "sparse" in info:
            raise ValueError("Sparse accessors are unsupported by the tile optimizer")
        view = views[info["bufferView"]]
        dtype = np.dtype(dtypes[info["componentType"]])
        width = widths[info["type"]]
        return np.ndarray(
            (info["count"], width), dtype=dtype, buffer=source,
            offset=view.get("byteOffset", 0) + info.get("byteOffset", 0),
            strides=(view.get("byteStride", dtype.itemsize * width), dtype.itemsize),
        )

    binary = bytearray()
    new_views = []
    new_accessors = []

    def append_view(data, target=None, alignment=4):
        binary.extend(b"\0" * (-len(binary) % alignment))
        view = {"buffer": 0, "byteOffset": len(binary), "byteLength": len(data)}
        if target is not None:
            view["target"] = target
        binary.extend(data)
        new_views.append(view)
        return len(new_views) - 1

    def append_accessor(data, component_type, shape, target, normalized=False, bounds=False):
        payload = data.tobytes()
        stride = data.dtype.itemsize * (data.shape[1] if data.ndim > 1 else 1)
        aligned_stride = (stride + 3) & ~3
        if target == 34962 and aligned_stride != stride:
            aligned = np.zeros((len(data), aligned_stride), dtype=np.uint8)
            aligned[:, :stride] = np.ascontiguousarray(data).view(np.uint8).reshape(len(data), stride)
            view = append_view(aligned.tobytes(), target)
            new_views[view]["byteStride"] = aligned_stride
        else:
            view = append_view(payload, target)
        info = {
            "bufferView": view,
            "componentType": component_type, "type": shape, "count": len(data),
        }
        if normalized:
            info["normalized"] = True
        if bounds:
            info["min"] = data.min(axis=0).tolist()
            info["max"] = data.max(axis=0).tolist()
        new_accessors.append(info)
        return len(new_accessors) - 1

    materials = doc.get("materials", [])
    default_material = len(materials)
    materials.append({"name": "Default unlit"})
    doc["materials"] = materials
    for material in materials:
        material.pop("normalTexture", None)
        material.pop("occlusionTexture", None)
        material.pop("emissiveTexture", None)
        material.pop("emissiveFactor", None)
        pbr = material.setdefault("pbrMetallicRoughness", {})
        for field in ("metallicFactor", "roughnessFactor", "metallicRoughnessTexture"):
            pbr.pop(field, None)
        material["extensions"] = {"KHR_materials_unlit": {}}

    texture_keys = {}
    texture_ids = {}
    image_keys = {}
    for i, texture in enumerate(doc.get("textures", [])):
        image_id = texture.get("source")
        if image_id is None or texture.get("extensions"):
            continue
        if image_id not in image_keys:
            image = doc["images"][image_id]
            view = views[image["bufferView"]]
            start = view.get("byteOffset", 0)
            image_keys[image_id] = (image.get("mimeType"), hashlib.sha256(
                memoryview(source)[start:start + view["byteLength"]]).digest())
        sampler_id = texture.get("sampler")
        sampler = doc["samplers"][sampler_id] if sampler_id is not None else {}
        key = image_keys[image_id], json.dumps(sampler, sort_keys=True)
        texture_keys[i] = texture_ids.setdefault(key, i)
    for material in materials:
        info = material["pbrMetallicRoughness"].get("baseColorTexture")
        if info is not None:
            info["index"] = texture_keys.get(info["index"], info["index"])

    # Deduplicate identical material definitions within the tile.
    material_ids = {}
    canonical = []
    for material in materials:
        signature = json.dumps({k: v for k, v in material.items() if k != "name"}, sort_keys=True)
        canonical.append(material_ids.setdefault(signature, len(canonical)))

    buckets = defaultdict(list)
    seen = set()
    primitive_count = 0
    nodes = doc["nodes"]

    def visit(node_index, parent):
        nonlocal primitive_count
        node = nodes[node_index]
        world = parent @ mat4_from_node(node)
        if "mesh" in node:
            name = node.get("name")
            if name not in name_to_batch_id or name in seen:
                raise RuntimeError(f"Unexpected or duplicate exported mesh node: {name!r}")
            seen.add(name)
            batch_id = name_to_batch_id[name]
            for primitive in doc["meshes"][node["mesh"]]["primitives"]:
                mode = primitive.get("mode", 4)
                if mode not in (0, 1, 4) or primitive.get("extensions") or primitive.get("targets"):
                    raise ValueError(f"Unsupported primitive on {name!r}")
                attributes = {k: v for k, v in primitive["attributes"].items()
                              if k == "POSITION" or k.startswith(("TEXCOORD_", "COLOR_"))}
                layout = tuple(sorted(
                    (k, accessors[v]["componentType"], accessors[v]["type"],
                     accessors[v].get("normalized", False)) for k, v in attributes.items()
                ))
                material = primitive.get("material", default_material)
                if material is not None:
                    material = canonical[material]
                transparent = material is not None and materials[material].get("alphaMode") == "BLEND"
                # Keep transparent primitives separate for render sorting.
                sort_key = primitive_count if transparent else None
                buckets[material, mode, layout, sort_key].append((attributes, primitive, world, batch_id))
                primitive_count += 1
        for child in node.get("children", []):
            visit(child, world)

    scene_index = doc.get("scene", 0)
    for root in doc["scenes"][scene_index].get("nodes", []):
        visit(root, Matrix.Identity(4))
    missing = name_to_batch_id.keys() - seen
    if missing or not buckets:
        raise RuntimeError(f"Missing exported mesh nodes: {', '.join(sorted(missing)[:10])}")

    merged = []
    instanced = []
    low, high = np.full(3, np.inf), np.full(3, -np.inf)
    num_features = len(records)
    id_type = 5123 if num_features <= 65536 else 5126
    id_dtype = dtypes[id_type]
    feature = {"featureCount": num_features, "attribute": 0, "propertyTable": 0}

    def feature_accessor(ids, per_vertex):
        values = np.asarray(ids, dtype=id_dtype)
        if per_vertex and id_type == 5123:
            aligned = np.zeros((len(values), 2), dtype="<u2")
            aligned[:, 0] = values
            view = append_view(aligned.tobytes(), 34962)
            new_views[view]["byteStride"] = 4
            new_accessors.append({"bufferView": view, "componentType": id_type,
                                  "count": len(values), "type": "SCALAR"})
            return len(new_accessors) - 1
        return append_accessor(values, id_type, "SCALAR", 34962 if per_vertex else None)

    def write_primitive(material, mode, layout, values, indices):
        attrs = {
            key: append_accessor(values[key], component, shape, 34962,
                                 normalized=normalized, bounds=key == "POSITION")
            for key, component, shape, normalized in layout
        }
        component = 5123 if len(values["POSITION"]) <= 65535 else 5125
        index_accessor = append_accessor(indices.astype(dtypes[component]), component, "SCALAR", 34963)
        return {"attributes": attrs, "indices": index_accessor, "material": material, "mode": mode}

    def fit_pose(template, positions):
        center = positions.mean(axis=0)
        left, _, right = np.linalg.svd(template.T @ (positions - center))
        rotation = left @ right
        if np.linalg.det(rotation) < 0:
            left[:, -1] *= -1
            rotation = left @ right
        q = Matrix(rotation.T.tolist()).to_quaternion().normalized()
        xyz = center.astype("<f4")
        xyzw = np.asarray((q.x, q.y, q.z, q.w), dtype="<f4")
        actual = template @ np.asarray(q.to_matrix(), dtype=np.float64).T + xyz
        if np.max(np.linalg.norm(actual - positions, axis=1)) > 0.005:
            return None
        return xyz, xyzw

    hashes = {}
    def fingerprint(index):
        if index not in hashes:
            hashes[index] = hashlib.sha256(read_accessor(index).tobytes()).digest()
        return hashes[index]

    for (material, mode, layout, sort_key), entries in buckets.items():
        candidates, ordinary = defaultdict(list), []
        for attributes, primitive, world, batch_id in entries:
            matrix = np.asarray([tuple(row) for row in world], dtype=np.float64)
            values = {key: read_accessor(i) for key, i in attributes.items()}
            world_positions = values["POSITION"] @ matrix[:3, :3].T + matrix[:3, 3]
            positions = projection.gltf_positions(world_positions).astype("<f4")
            values["POSITION"] = positions
            low = np.minimum(low, positions.min(axis=0))
            high = np.maximum(high, positions.max(axis=0))
            index = primitive.get("indices")
            indices = (read_accessor(index).reshape(-1).astype("<u4") if index is not None
                       else np.arange(len(positions), dtype="<u4"))
            mirrored = (world.to_3x3().determinant() < 0) != projection.swap_xy
            if mode == 4 and mirrored:
                indices = indices.reshape(-1, 3)[:, [0, 2, 1]].reshape(-1)
            item = values, indices, batch_id
            if mode == 4 and sort_key is None and len(entries) > 1:
                key = (tuple(fingerprint(attributes[k]) for k, *_ in layout),
                       fingerprint(index) if index is not None else None, mirrored)
                candidates[key].append(item)
            else:
                ordinary.append(item)

        for items in candidates.values():
            if len(items) < 2:
                ordinary.extend(items)
                continue
            sample, indices, _ = items[0]
            template = sample["POSITION"].astype("<f8")
            template = (template - template.mean(axis=0)).astype("<f4")
            translations, rotations, ids, matched = [], [], [], []
            for item in items:
                values, _, batch_id = item
                pose = fit_pose(template.astype("<f8"), values["POSITION"].astype("<f8"))
                if pose is None:
                    ordinary.append(item)
                    continue
                xyz, xyzw = pose
                translations.append(xyz)
                rotations.append(xyzw)
                ids.append(batch_id)
                matched.append(item)
            if len(matched) < 2:
                ordinary.extend(matched)
                continue
            output = write_primitive(material, mode, layout, dict(sample, POSITION=template), indices)
            attrs = {
                "TRANSLATION": append_accessor(np.asarray(translations, dtype="<f4"), 5126, "VEC3", None),
                "ROTATION": append_accessor(np.asarray(rotations, dtype="<f4"), 5126, "VEC4", None),
                "_FEATURE_ID_0": feature_accessor(ids, False),
            }
            instanced.append((output, attrs, len(ids)))

        if ordinary:
            columns, indices, ids = defaultdict(list), [], []
            offset = 0
            for values, index, batch_id in ordinary:
                count = len(values["POSITION"])
                for key, value in values.items():
                    columns[key].append(value)
                indices.append(index + offset)
                ids.extend([batch_id] * count)
                offset += count
            output = write_primitive(material, mode, layout,
                                     {k: np.concatenate(v) for k, v in columns.items()},
                                     np.concatenate(indices))
            output["attributes"]["_FEATURE_ID_0"] = feature_accessor(ids, True)
            output["extensions"] = {"EXT_mesh_features": {"featureIds": [feature]}}
            merged.append(output)

    # Only base-color textures contribute to the unlit output.
    textures = doc.get("textures", [])
    images = doc.get("images", [])
    output_textures = []
    output_images = []
    texture_map = {}
    image_map = {}
    image_views = {}

    def keep_image(old_id):
        if old_id not in image_map:
            image = dict(images[old_id])
            if "bufferView" in image:
                view = views[image["bufferView"]]
                start = view.get("byteOffset", 0)
                payload = memoryview(source)[start:start + view["byteLength"]]
                signature = (image.get("mimeType"), hashlib.sha256(payload).digest())
                if signature not in image_views:
                    image_views[signature] = append_view(payload)
                image["bufferView"] = image_views[signature]
            image_map[old_id] = len(output_images)
            output_images.append(image)
        return image_map[old_id]

    primitives = merged + [item[0] for item in instanced]
    used_materials = sorted({p["material"] for p in primitives})
    material_map = {old_id: new_id for new_id, old_id in enumerate(used_materials)}
    doc["materials"] = [materials[i] for i in used_materials]
    for primitive in primitives:
        primitive["material"] = material_map[primitive["material"]]
    for material in doc["materials"]:
        base_color = material["pbrMetallicRoughness"].get("baseColorTexture")
        if base_color is None:
            continue
        old_id = base_color["index"]
        if old_id not in texture_map:
            texture = textures[old_id]
            if "source" in texture:
                texture["source"] = keep_image(texture["source"])
            for extension in texture.get("extensions", {}).values():
                if "source" in extension:
                    extension["source"] = keep_image(extension["source"])
            texture_map[old_id] = len(output_textures)
            output_textures.append(texture)
        base_color["index"] = texture_map[old_id]
    for key, items in (("textures", output_textures), ("images", output_images)):
        if items:
            doc[key] = items
        else:
            doc.pop(key, None)

    properties = {}
    schema = {}
    string_fields = {"max_handle": "max_handle", "name": "name", "type": "type"}
    if isinstance(records[0]["featureId"], str):
        string_fields["id"] = "featureId"
    else:
        ids = np.asarray([record["id"] for record in records], dtype="<f8")
        properties["id"] = {"values": append_view(ids.tobytes(), alignment=8)}
        schema["id"] = {"type": "SCALAR", "componentType": "FLOAT64"}
    string_fields.update({name: name for name in custom_fields})
    for field, record_key in string_fields.items():
        strings = [str(record[record_key]).encode("utf-8") for record in records]
        offsets = [0]
        for value in strings:
            offsets.append(offsets[-1] + len(value))
        properties[field] = {
            "values": append_view(b"".join(strings) or b"\0"),
            "stringOffsets": append_view(np.asarray(offsets, dtype="<u4").tobytes()),
            "stringOffsetType": "UINT32",
        }
        schema[field] = {"type": "STRING"}
    doc.setdefault("extensions", {})["EXT_structural_metadata"] = {
        "schema": {"classes": {"feature": {"properties": schema}}},
        "propertyTables": [{"class": "feature", "count": num_features, "properties": properties}],
    }
    doc["bufferViews"] = new_views
    doc["accessors"] = new_accessors
    doc["meshes"] = [{"primitives": merged}] if merged else []
    doc["nodes"] = [{"mesh": 0}] if merged else []
    for primitive, attributes, _ in instanced:
        doc["nodes"].append({"mesh": len(doc["meshes"]), "extensions": {
            "EXT_mesh_gpu_instancing": {"attributes": attributes},
            "EXT_instance_features": {"featureIds": [feature]},
        }})
        doc["meshes"].append({"primitives": [primitive]})
    doc["scenes"] = [{"nodes": list(range(len(doc["nodes"])))}]
    doc["scene"] = 0
    doc.pop("animations", None)
    doc.pop("skins", None)
    used = set(doc.get("extensionsUsed", []))
    used.update(("KHR_materials_unlit", "EXT_structural_metadata"))
    if merged:
        used.add("EXT_mesh_features")
    if instanced:
        used.update(("EXT_mesh_gpu_instancing", "EXT_instance_features"))
        required = set(doc.get("extensionsRequired", []))
        required.add("EXT_mesh_gpu_instancing")
        doc["extensionsRequired"] = sorted(required)
    doc["extensionsUsed"] = sorted(used)
    write_glb(path, doc, binary)
    bounds = ([float(low[0]), float(-high[2]), float(low[1])],
              [float(high[0]), float(-low[2]), float(high[1])])
    return primitive_count, len(primitives), len(instanced), sum(item[2] for item in instanced), bounds


def mat4_from_node(node):
    if "matrix" in node:
        vals = node["matrix"]
        return Matrix((vals[0:4], vals[4:8], vals[8:12], vals[12:16])).transposed()
    t = node.get("translation", (0, 0, 0))
    r = node.get("rotation", (0, 0, 0, 1))
    s = node.get("scale", (1, 1, 1))
    from mathutils import Quaternion, Vector
    return Matrix.Translation(Vector(t)) @ Quaternion((r[3], r[0], r[1], r[2])).to_matrix().to_4x4() @ Matrix.Diagonal((s[0], s[1], s[2], 1.0))


class SourceProjection:
    """Map source XY to WGS84, and source glTF world positions into the tileset frame."""

    def __init__(self, args):
        try:
            from pyproj import CRS, Transformer
        except ImportError as exc:
            raise RuntimeError("--srid requires pyproj in Blender's Python environment") from exc
        source = CRS.from_epsg(args.srid)
        if not (source.is_projected or source.is_geographic) or len(source.axis_info) != 2:
            raise ValueError("--srid must identify a two-dimensional projected or geographic CRS")
        self.to_lon_lat = Transformer.from_crs(source, "EPSG:4326", always_xy=True)
        self.to_ecef = Transformer.from_crs("EPSG:4979", "EPSG:4978", always_xy=True)
        self.offset_x, self.offset_y = args.source_origin
        self.anchor_lon, self.anchor_lat = self.to_lon_lat.transform(
            self.offset_x, self.offset_y, errcheck=True)
        self.swap_xy = args.swap_source_xy
        self.height_offset = args.origin_alt
        self.anchor = enu_gltf_to_ecef(self.anchor_lon, self.anchor_lat, args.origin_alt)

    def geographic(self, x, y, z):
        if self.swap_xy:
            x, y = y, x
        lon, lat = self.to_lon_lat.transform(x + self.offset_x, y + self.offset_y, errcheck=True)
        return lon, lat, z + self.height_offset

    def gltf_positions(self, positions):
        import numpy as np

        lon, lat, height = self.geographic(positions[:, 0], -positions[:, 2], positions[:, 1])
        xyz = np.column_stack(self.to_ecef.transform(lon, lat, height, errcheck=True))
        anchor = np.asarray(self.anchor).reshape(4, 4)
        return (xyz - anchor[3, :3]) @ anchor[:3, :3].T


def lod_tile_uri(geohash, lod):
    return f"tiles/lod{lod}/{geohash}.glb"


def object_center_and_radius(obj, depsgraph, projection):
    """Classify each complete object using its evaluated bounds in meters."""
    import numpy as np
    from mathutils import Vector

    evaluated = obj.evaluated_get(depsgraph)
    corners = [evaluated.matrix_world @ Vector(corner) for corner in evaluated.bound_box]
    if not corners or all(tuple(corner) == (-1.0, -1.0, -1.0) for corner in evaluated.bound_box):
        raise ValueError(f"No evaluated bounds for {obj.name!r}")
    center = sum(corners, Vector((0.0, 0.0, 0.0))) / len(corners)
    points = np.asarray([(p.x, p.z, -p.y) for p in corners + [center]], dtype=np.float64)
    local = projection.gltf_positions(points)
    radius = float(np.linalg.norm(local[:-1] - local[-1], axis=1).max())
    if not math.isfinite(radius):
        raise ValueError(f"Invalid bounds radius for {obj.name!r}")
    return projection.geographic(center.x, center.y, center.z), radius


def union_bounds(bounds):
    return (
        [min(lo[axis] for lo, _ in bounds) for axis in range(3)],
        [max(hi[axis] for _, hi in bounds) for axis in range(3)],
    )


def build_lod_partition(geohash, bounds_by_lod, detail_distance, parent_error):
    def content_tile(lod):
        bounds = bounds_by_lod[lod]
        return {
            "boundingVolume": {"box": bounding_box(*bounds)},
            "geometricError": 0,
            "content": {"uri": lod_tile_uri(geohash, lod)},
        }

    if 3 not in bounds_by_lod:
        return content_tile(2)

    detail = content_tile(3)
    center = detail["boundingVolume"]["box"][:3]
    detail["viewerRequestVolume"] = {"sphere": center + [detail_distance]}
    if 2 not in bounds_by_lod:
        return detail

    parent = content_tile(2)
    parent["content"]["boundingVolume"] = parent["boundingVolume"]
    parent["boundingVolume"] = {"box": bounding_box(*union_bounds(list(bounds_by_lod.values())))}
    parent["geometricError"] = parent_error
    parent["refine"] = "ADD"
    parent["children"] = [detail]
    return parent


def main():
    args = parse_args()
    custom_fields = parse_feature_fields(args.feature_field)
    run_started = time.perf_counter()
    startup_timings = {}
    fbx_path = os.path.abspath(args.fbx_file)
    out_dir = os.path.abspath(args.output_dir)
    if not os.path.isfile(fbx_path):
        raise FileNotFoundError("FBX file not found: " + fbx_path)
    if not math.isfinite(args.min_view_distance) or args.min_view_distance < 0:
        raise ValueError("--min-view-distance must be finite and nonnegative")
    if not math.isfinite(args.root_geometric_error) or args.root_geometric_error < 0:
        raise ValueError("--root-geometric-error must be finite and nonnegative")
    # Reference camera: 720-pixel drawing buffer, 90-degree vertical FOV, SSE 16.
    # Give the reference distance one extra pixel of screen-space error margin.
    reference_error = args.min_view_distance * (2.0 * 17.0 / 720.0)
    if not math.isfinite(args.lod_radius_m) or args.lod_radius_m <= 0:
        raise ValueError("--lod-radius-m must be finite and positive")
    if not math.isfinite(args.lod3_distance_m) or args.lod3_distance_m <= 0:
        raise ValueError("--lod3-distance-m must be finite and positive")
    # Keep SSE refinement permissive near the detail request sphere.
    # viewerRequestVolume provides the separate, explicit LOD3 distance gate.
    root_geometric_error = max(args.root_geometric_error, reference_error, args.lod3_distance_m)
    if not 1 <= args.geohash_level <= 12:
        raise ValueError("--geohash-level must be between 1 and 12")
    if not all(math.isfinite(value) for value in args.source_origin):
        raise ValueError("--source-origin coordinates must be finite")
    projection = SourceProjection(args)
    print(f"WGS84 tileset anchor: {projection.anchor_lon:.9f}, {projection.anchor_lat:.9f}", flush=True)
    os.makedirs(out_dir, exist_ok=True)
    for lod in (2, 3):
        os.makedirs(os.path.join(out_dir, "tiles", f"lod{lod}"), exist_ok=True)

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
        try:
            feature_id = args.id_start + int(handle, 10)
        except ValueError as exc:
            raise ValueError(f"Object {obj.name!r} has a non-integer MaxHandle: {handle!r}") from exc
        if abs(feature_id) > 9007199254740991:
            raise ValueError(f"Feature ID {feature_id} exceeds JavaScript safe integer range")
        records.append((feature_id, handle, obj.name, obj.type, obj))
    duplicate_ids = sorted(key for key, count in Counter(row[0] for row in records).items() if count > 1)
    if duplicate_ids:
        duplicates = ", ".join(map(str, duplicate_ids[:20]))
        raise RuntimeError(f"Duplicate computed feature IDs: {duplicates}")
    records.sort(key=lambda row: row[0])
    startup_timings["collect_validate_sort"] = time.perf_counter() - collect_started
    print(
        f"已识别并排序 {len(records)} 个 MaxHandle 网格，用时 "
        f"{format_seconds(startup_timings['collect_validate_sort'])}",
        flush=True,
    )

    geohash_started = time.perf_counter()
    geohash_groups = defaultdict(list)
    depsgraph_started = time.perf_counter()
    depsgraph = bpy.context.evaluated_depsgraph_get()
    print(f"初始依赖图求值 {format_seconds(time.perf_counter() - depsgraph_started)}", flush=True)
    hash_progress_step = max(1, math.ceil(len(records) / 20))
    for index, (feature_id, handle, name, object_type, obj) in enumerate(records, 1):
        (center_lon, center_lat, center_height), radius = object_center_and_radius(
            obj, depsgraph, projection)
        lod = 2 if radius >= args.lod_radius_m else 3
        geohash = geohash_encode(center_lon, center_lat, args.geohash_level)
        group = geohash_groups[geohash, lod]
        record = {
            "geohash": geohash,
            "lod": lod,
            "tile_uri": lod_tile_uri(geohash, lod),
            "batch_id": len(group),
            "radius_m": radius,
            "id": feature_id,
            "featureId": f"{args.feature_prefix}{feature_id}" if args.feature_prefix else feature_id,
            "max_handle": handle,
            "name": name,
            "type": object_type,
            "source_obj": obj,
            "center_lon": center_lon,
            "center_lat": center_lat,
            "center_height": center_height,
        }
        for field, parts in custom_fields.items():
            record[field] = "".join(
                literal + (str(record[key]) if key is not None else "")
                for literal, key, _, _ in parts
            )
        group.append(record)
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
        f"准备完成：{len(records)} 个模型分到 {len(geohash_groups)} 个 geohash/LOD 批次，"
        f"geohash 计算用时 {format_seconds(startup_timings['geohash_assignment'])}",
        flush=True,
    )

    # Deselect the imported scene once. Repeating this over thousands of objects
    # for every feature made the original per-object exporter quadratic.
    bpy.ops.object.select_all(action="DESELECT")
    partition_bounds = defaultdict(dict)
    all_bounds = []
    total_groups = len(geohash_groups)
    total_started = run_started
    completed_models = 0
    for group_index, (geohash, lod) in enumerate(sorted(geohash_groups), 1):
        group_records = geohash_groups[geohash, lod]
        group_started = time.perf_counter()
        group_size = len(group_records)
        print(
            f"\n[geohash {group_index}/{total_groups}] {geohash} LOD{lod}: "
            f"开始处理 {group_size} 个模型；总体已完成 {completed_models}/{len(records)}",
            flush=True,
        )
        name_to_batch_id = {}
        selected = []
        selection_started = time.perf_counter()
        try:
            for batch_id, record in enumerate(group_records):
                obj = record["source_obj"]
                obj.select_set(True)
                selected.append(obj)
                name_to_batch_id[obj.name] = batch_id
            print(f"  选择原始对象用时 {format_seconds(time.perf_counter() - selection_started)}", flush=True)

            with tempfile.TemporaryDirectory(prefix="gltf-", dir=out_dir) as temp_dir:
                glb_path = os.path.join(temp_dir, geohash + ".glb")
                print("  开始直接导出 GLB...", flush=True)
                export_started = time.perf_counter()
                result = bpy.ops.export_scene.gltf(
                    filepath=glb_path,
                    export_format="GLB",
                    use_selection=True,
                    export_apply=True,
                    export_yup=True,
                    export_animations=False,
                    export_skins=False,
                    export_morph=False,
                    export_cameras=False,
                    export_lights=False,
                )
                if "FINISHED" not in result:
                    raise RuntimeError(f"GLB export failed for {geohash}: {result}")
                print(f"  GLB 导出用时 {format_seconds(time.perf_counter() - export_started)}", flush=True)

                batch_started = time.perf_counter()
                before_bytes = os.path.getsize(glb_path)
                before, after, groups, instances, bounds = optimize_tile_glb(
                    glb_path, name_to_batch_id, projection, group_records, custom_fields)
                print(f"  primitive: {before} → {after}，实例组 {groups}，实例绘制项 {instances}，"
                      f"GLB: {before_bytes / 1048576:.2f} → "
                      f"{os.path.getsize(glb_path) / 1048576:.2f} MiB，"
                      f"用时 {format_seconds(time.perf_counter() - batch_started)}", flush=True)
                os.replace(glb_path, os.path.join(out_dir, lod_tile_uri(geohash, lod)))
        finally:
            for obj in selected:
                obj.select_set(False)

        all_bounds.append(bounds)
        completed_models += group_size
        group_elapsed = time.perf_counter() - group_started
        total_elapsed = time.perf_counter() - total_started
        overall_rate = completed_models / total_elapsed if total_elapsed > 0 else 0.0
        remaining_models = len(records) - completed_models
        eta = remaining_models / overall_rate if overall_rate > 0 else 0.0
        print(
            f"[geohash {group_index}/{total_groups}] {geohash} LOD{lod} 完成："
            f"本片用时 {format_duration(group_elapsed)}；"
            f"总体进度 {completed_models}/{len(records)} ({completed_models / len(records):.1%})；"
            f"累计 {format_duration(total_elapsed)}，预计剩余 {format_duration(eta)}",
            flush=True,
        )
        partition_bounds[geohash][lod] = bounds

    partition_tiles = [
        build_lod_partition(geohash, bounds_by_lod, args.lod3_distance_m, root_geometric_error)
        for geohash, bounds_by_lod in sorted(partition_bounds.items())
    ]
    root_min, root_max = union_bounds(all_bounds)
    # 3D Tiles rotates glTF Y-up into tile-local Z-up before applying the tile transform.
    gltf_to_ecef = projection.anchor
    east, up, south, origin = (gltf_to_ecef[i:i + 4] for i in range(0, 16, 4))
    enu_to_ecef = east + [-south[0], -south[1], -south[2], 0.0] + up + origin
    tileset = {
        "asset": {"version": "1.1"},
        "geometricError": root_geometric_error,
        "root": {
            "boundingVolume": {"box": bounding_box(root_min, root_max)},
            "geometricError": root_geometric_error,
            "refine": "ADD",
            "transform": enu_to_ecef,
            "children": partition_tiles,
        },
    }
    tileset_path = os.path.join(out_dir, "tileset.json")
    with open(tileset_path, "w", encoding="utf-8") as f:
        json.dump(tileset, f, ensure_ascii=False, indent=2)
        f.write("\n")
    csv_path = os.path.join(out_dir, "features.csv")
    write_features_csv(csv_path, geohash_groups, custom_fields)
    print(f"\nDone: {len(records)} clickable features in {len(partition_tiles)} geohash partitions", flush=True)
    print("Tileset:", tileset_path, flush=True)
    for lod in (2, 3):
        groups = [items for (_, level), items in geohash_groups.items() if level == lod]
        print(f"LOD{lod}: {len(groups)} tiles, {sum(map(len, groups))} features", flush=True)
    print(f"参考细化距离下限: {args.min_view_distance:g} m, 根节点 geometricError: {root_geometric_error:.3f}", flush=True)
    print(f"CSV: {csv_path} ({len(records)} rows)", flush=True)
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
