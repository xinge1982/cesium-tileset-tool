#!/usr/bin/env python3
"""Stretch a single open SVG profile and sweep it into a thick GLB panel.

Install: python -m pip install svgpathtools
Example: python sweep_guardrail_svg.py profile.svg panel.glb --height-mm 310 --width-mm 85
Dimensions are measured on the zero-thickness profile, before adding the sheet.
"""

import argparse
import json
import math
import struct
from collections import Counter
from pathlib import Path

from svgpathtools import Document


def positive(value):
    number = float(value)
    if not math.isfinite(number) or number <= 0:
        raise argparse.ArgumentTypeError("expected a finite positive number")
    return number


def read_profile(filename, height, width, tolerance, flip_depth, path_id):
    paths = Document(str(filename), strict_transform_parsing=True).paths()
    if path_id:
        matches = [p for p in paths if p.element.get('id') == path_id]
        if matches:
            paths = matches
        elif len(paths) != 1 or path_id != 'sweep-profile':
            raise ValueError(f"expected one path with id {path_id!r}")
    if len(paths) != 1:
        raise ValueError("provide one open SVG path or select it with --path-id")
    path = paths[0]
    if not path or not path.iscontinuous() or path.isclosed():
        raise ValueError("the profile must be a single continuous open path")
    xmin, xmax, ymin, ymax = path.bbox()
    if xmax <= xmin or ymax <= ymin:
        raise ValueError("the path needs nonzero height and width")

    def scale(p):
        y = (ymax-p.imag) * height/(ymax-ymin)
        z = (p.real-xmin if flip_depth else xmax-p.real) * width/(xmax-xmin)
        return complex(y, z)

    points = [scale(path.start)]
    for segment in path:
        def sample(lo, hi, a, b, level):
            probes = [scale(segment.point(lo+(hi-lo)*f)) for f in (.25,.5,.75)]
            chord = b-a
            if abs(chord) > 1e-12:
                t = [((p-a)*chord.conjugate()).real/(abs(chord)**2) for p in probes]
                error = max(abs(p-a-chord*min(1,max(0,u))) for p,u in zip(probes,t))
                if error <= tolerance and 0 <= t[0] <= t[1] <= t[2] <= 1:
                    if abs(points[-1]-b) > 1e-10:
                        points.append(b)
                    return
            elif max(abs(p-a) for p in probes) < 1e-10:
                return
            if level >= 20:
                raise ValueError("could not sample the profile at the requested tolerance")
            mid = (lo+hi)/2
            sample(lo,mid,a,probes[1],level+1)
            sample(mid,hi,probes[1],b,level+1)

        sample(0,1,scale(segment.start),scale(segment.end),0)
    if points[-1].real < points[0].real:
        points.reverse()

    # Account for any analytical extrema between samples, keeping the sampled
    # centerline dimensions exact to the values specified on the command line.
    lower = complex(min(p.real for p in points), min(p.imag for p in points))
    span = complex(max(p.real for p in points), max(p.imag for p in points))-lower
    if span.real <= 0 or span.imag <= 0:
        raise ValueError("increase sampling accuracy for this profile")
    points = [complex((p.real-lower.real)*height/span.real,
                      (p.imag-lower.imag)*width/span.imag) for p in points]
    return points, (xmax-xmin, ymax-ymin)


def unit(v):
    return v/abs(v)


def cross(a, b):
    return (a[1]*b[2]-a[2]*b[1], a[2]*b[0]-a[0]*b[2], a[0]*b[1]-a[1]*b[0])


def sub(a, b):
    return tuple(x-y for x,y in zip(a,b))


def dot(a, b):
    return sum(x*y for x,y in zip(a,b))


def check_section(front, back):
    polygon = front + back[::-1]
    edges = list(zip(polygon, polygon[1:]+polygon[:1]))

    def orient(a,b,c):
        return ((b-a).conjugate()*(c-a)).imag

    for i,(a,b) in enumerate(edges):
        for j in range(i+2,len(edges)):
            if i == 0 and j == len(edges)-1:
                continue
            c,d = edges[j]
            if (max(a.real,b.real) < min(c.real,d.real)
                    or max(c.real,d.real) < min(a.real,b.real)
                    or max(a.imag,b.imag) < min(c.imag,d.imag)
                    or max(c.imag,d.imag) < min(a.imag,b.imag)):
                continue
            if orient(a,b,c)*orient(a,b,d) <= 0 and orient(c,d,a)*orient(c,d,b) <= 0:
                raise ValueError("thickened section intersects itself; smooth the profile or reduce --thickness-mm")


def sweep(points, length, thickness):
    segment_normals = [1j*unit(b-a) for a,b in zip(points,points[1:])]
    normals = [segment_normals[0]]
    offsets = [normals[0]*thickness/2]
    for a,b in zip(segment_normals,segment_normals[1:]):
        if abs(a+b) < .25:
            raise ValueError("profile contains a near reversal; smooth that node")
        n = unit(a+b)
        normals.append(n)
        offsets.append(n*(thickness/2)/(n*a.conjugate()).real)
    normals.append(segment_normals[-1])
    offsets.append(normals[-1]*thickness/2)
    front = [p+o for p,o in zip(points,offsets)]
    back = [p-o for p,o in zip(points,offsets)]
    check_section(front,back)

    perimeter = front+back
    min_y = min(p.real for p in perimeter)
    min_z = min(p.imag for p in perimeter)
    origin = complex(min_y,min_z)
    front = [p-origin for p in front]
    back = [p-origin for p in back]
    positions, normals_out, uvs, indices = [], [], [], []
    distances = [0.]
    for a,b in zip(points,points[1:]):
        distances.append(distances[-1]+abs(b-a))

    def vertex(x, p, normal, uv):
        index = len(positions)
        positions.append((x,p.real,p.imag))
        normals_out.append(normal)
        uvs.append(uv)
        return index

    def quad(a,b,c,d):
        indices.extend((a,b,c,a,c,d))

    for side,sign in [(front,1),(back,-1)]:
        base = len(positions)
        for p,n,distance in zip(side,normals,distances):
            for x in (0.,length):
                vertex(x,p,(0,sign*n.real,sign*n.imag),(x/length,distance/distances[-1]))
        for i in range(len(side)-1):
            a = base+2*i
            if sign == 1:
                quad(a,a+1,a+3,a+2)
            else:
                quad(a,a+2,a+3,a+1)

    def cap(points, normal):
        coords = [(x,p.real,p.imag) for x,p in points]
        a,b,c = coords[:3]
        if dot(cross(sub(b,a),sub(c,a)),normal) < 0:
            points.reverse()
        quad(*(vertex(x,p,normal,uv) for (x,p),uv in zip(points,((0,0),(1,0),(1,1),(0,1)))))

    for a,b,c,d in zip(front,front[1:],back,back[1:]):
        for x,sign in ((0.,-1),(length,1)):
            cap([(x,a),(x,b),(x,d),(x,c)],(sign,0,0))
    for i,sign in ((0,-1),(-1,1)):
        tangent = sign*segment_normals[i]*-1j
        cap([(0.,front[i]),(length,front[i]),(length,back[i]),(0.,back[i])],
            (0,tangent.real,tangent.imag))

    edges = Counter()
    for i in range(0,len(indices),3):
        a,b,c = (positions[j] for j in indices[i:i+3])
        vector = cross(sub(b,a),sub(c,a))
        if not all(dot(vector,normals_out[j]) > 0 for j in indices[i:i+3]):
            raise ValueError("invalid face orientation; smooth the SVG or reduce the thickness")
        edges.update(tuple(sorted(edge)) for edge in ((a,b),(b,c),(c,a)))
    if set(edges.values()) != {2}:
        raise ValueError("the swept mesh did not close")
    return positions,normals_out,uvs,indices


def write_glb(filename, mesh, metadata):
    vertices, normals, uvs, indices = mesh
    binary, views, accessors = bytearray(), [], []
    index_format, index_component = ('H',5123) if len(vertices) <= 65536 else ('I',5125)
    for values, layout, kind, component, target in (
        (vertices,'fff','VEC3',5126,34962),(normals,'fff','VEC3',5126,34962),
        (uvs,'ff','VEC2',5126,34962),([(i,) for i in indices],index_format,'SCALAR',index_component,34963),
    ):
        binary.extend(bytes(-len(binary)%4))
        offset = len(binary)
        for value in values:
            binary.extend(struct.pack('<'+layout,*value))
        views.append(dict(buffer=0,byteOffset=offset,byteLength=len(binary)-offset,target=target))
        accessors.append(dict(bufferView=len(views)-1,componentType=component,count=len(values),type=kind))
    packed = list(struct.iter_unpack('<fff',binary[:12*len(vertices)]))
    accessors[0].update(min=[min(c) for c in zip(*packed)],max=[max(c) for c in zip(*packed)])
    binary.extend(bytes(-len(binary)%4))
    doc = {
        'asset': {'version':'2.0','generator':'sweep_guardrail_svg.py'},
        'scene':0,'scenes':[{'nodes':[0]}],'nodes':[{'mesh':0,'name':filename.stem}],
        'meshes':[{'primitives':[{'attributes':{'POSITION':0,'NORMAL':1,'TEXCOORD_0':2},'indices':3,'material':0}]}],
        'materials':[{'name':'Galvanized steel','pbrMetallicRoughness':{
            'baseColorFactor':[.57,.61,.64,1],'metallicFactor':.7,'roughnessFactor':.42,
        }}],
        'buffers':[{'byteLength':len(binary)}],'bufferViews':views,'accessors':accessors,'extras':metadata,
    }
    header = json.dumps(doc,separators=(',',':')).encode()
    header += b' '*(-len(header)%4)
    chunks = struct.pack('<I4s',len(header),b'JSON')+header
    chunks += struct.pack('<I4s',len(binary),b'BIN\0')+binary
    filename.parent.mkdir(parents=True,exist_ok=True)
    filename.write_bytes(struct.pack('<4sII',b'glTF',2,12+len(chunks))+chunks)
    return accessors[0]['max']


def main():
    parser = argparse.ArgumentParser(description=__doc__,formatter_class=argparse.RawDescriptionHelpFormatter)
    parser.add_argument('input_svg',type=Path)
    parser.add_argument('output_glb',type=Path)
    parser.add_argument('--height-mm',type=positive,required=True,help='stretched profile height in mm')
    parser.add_argument('--width-mm',type=positive,required=True,help='stretched profile depth in mm')
    parser.add_argument('--length-m',type=positive,default=4.,help='sweep length in metres (default: 4)')
    parser.add_argument('--thickness-mm',type=positive,default=3.,help='sheet thickness (default: 3)')
    parser.add_argument('--tolerance-mm',type=positive,default=.2,help='curve sampling tolerance (default: 0.2)')
    parser.add_argument('--flip-depth',action='store_true',help='map SVG right to +Z instead of left')
    parser.add_argument('--path-id',default='sweep-profile',help='SVG path id, optional for a single path')
    args = parser.parse_args()
    if args.output_glb.suffix.lower() != '.glb':
        parser.error('output filename must end in .glb')
    try:
        points, source_bounds = read_profile(args.input_svg,args.height_mm/1000,args.width_mm/1000,
                                             args.tolerance_mm/1000,args.flip_depth,args.path_id)
        mesh = sweep(points,args.length_m,args.thickness_mm/1000)
        bounds = write_glb(args.output_glb,mesh,{
            'profileHeightMm':args.height_mm,'profileWidthMm':args.width_mm,
            'thicknessMm':args.thickness_mm,'templateLengthMeters':args.length_m,
        })
    except (OSError, ValueError) as error:
        parser.error(str(error))
    w,h = source_bounds
    print(f'SVG path bounds: {w:.3f} wide x {h:.3f} high (SVG user units)')
    print(f'Profile: {args.width_mm:g} mm wide x {args.height_mm:g} mm high; {len(points)} samples')
    print(f'GLB: {bounds[0]:.4f} m long x {bounds[1]*1000:.3f} mm high x {bounds[2]*1000:.3f} mm deep')
    print(f'{args.output_glb} ({len(mesh[3])//3} triangles)')


if __name__ == '__main__':
    main()
