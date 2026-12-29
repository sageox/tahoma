import React, { createContext, useContext, useEffect, useMemo, useState } from "react";
import type { ThreeElements } from "@react-three/fiber";
import { RoundedBoxGeometry } from "three/examples/jsm/geometries/RoundedBoxGeometry.js";
import * as THREE from "three";
import { GLTFLoader } from "three/examples/jsm/loaders/GLTFLoader.js";
import { DRACOLoader } from "three/examples/jsm/loaders/DRACOLoader.js";
import { RGBELoader } from "three/examples/jsm/loaders/RGBELoader.js";
import type { StudioAtmosphere, StudioManifest, TextureSetManifest } from "../types";
import {
  createBrickMaps,
  createLeatherMaps,
  createOakFloorMaps,
  createPlasterMaps,
  createSlateMaps,
  createTimberMaps,
  createTravertineMaps,
  createWalnutMaps,
  type PBRMaterialMaps,
} from "./proceduralTextures";

// Furniture uses a fixed set of dimensions. Share the finished geometry across desks
// instead of extruding and recalculating creased normals for every copy.
const boxes = new Map<string, RoundedBoxGeometry>();

export function RoundedBox({
  args, radius, smoothness = 3, ...props
}: Omit<ThreeElements["mesh"], "args"> & {
  args: [number, number, number];
  radius: number;
  smoothness?: number;
}) {
  const segments = smoothness <= 2 ? 1 : 2;
  const key = `${args}:${radius}:${segments}`;
  let geometry = boxes.get(key);
  if (!geometry) {
    geometry = new RoundedBoxGeometry(...args, segments, radius);
    boxes.set(key, geometry);
  }
  return <mesh geometry={geometry} {...props} />;
}

export type StudioMaterialKey =
  | "oak_floor"
  | "walnut"
  | "brick"
  | "travertine"
  | "plaster"
  | "concrete"
  | "slate"
  | "leather"
  | "timber";

export interface StudioAssetsContextValue {
  assetsUrl: string;
  manifest: StudioManifest;
  materials: Record<StudioMaterialKey, PBRMaterialMaps>;
  props: Record<string, THREE.Group>;
  hdriTexture: THREE.DataTexture | null;
  hdriTextures: Partial<Record<StudioAtmosphere, THREE.DataTexture>>;
}

const EMPTY_MANIFEST: StudioManifest = {
  avatars: {},
  avatarList: [],
  props: {},
  textures: {},
};

const StudioAssetsContext = createContext<StudioAssetsContextValue | null>(null);

export function useStudioAssets(): StudioAssetsContextValue {
  const ctx = useContext(StudioAssetsContext);
  if (!ctx) {
    throw new Error("useStudioAssets must be used inside StudioAssetProvider");
  }
  return ctx;
}

function joinAssetUrl(base: string, rel: string): string {
  if (/^https?:\/\//i.test(rel) || rel.startsWith("/")) return rel;
  const cleanBase = base.replace(/\/+$/, "");
  const cleanRel = rel.replace(/^\/+/, "");
  return `${cleanBase}/${cleanRel}`;
}

function stemFromPath(p: string): string {
  const base = p.split("/").pop() || p;
  return base.replace(/\.[^.]+$/, "").toLowerCase();
}

function withCacheRev(path: string, rev: string): string {
  if (!rev || path.includes("?")) return path;
  return `${path}?v=${encodeURIComponent(rev)}`;
}

/**
 * Normalizes flexible manifest.json shapes (arrays, maps, or { id, path } lists)
 * produced by asset generation pipelines without assuming a rigid schema.
 */
function normalizeManifest(raw: unknown): StudioManifest {
  if (!raw || typeof raw !== "object") return EMPTY_MANIFEST;
  const obj = raw as Record<string, unknown>;
  const rev = typeof obj.updatedAt === "string" ? obj.updatedAt.slice(0, 19).replace(/[:T-]/g, "") : "";

  const avatars: Record<string, string> = {};
  const avatarList: string[] = [];
  const rawAvatars = obj.avatars;
  if (Array.isArray(rawAvatars)) {
    for (const item of rawAvatars) {
      if (typeof item === "string") {
        const versioned = withCacheRev(item, rev);
        avatars[stemFromPath(item)] = versioned;
        avatarList.push(versioned);
      } else if (item && typeof item === "object") {
        const rec = item as Record<string, unknown>;
        const path =
          (typeof rec.path === "string" && rec.path) ||
          (typeof rec.file === "string" && rec.file) ||
          (typeof rec.url === "string" && rec.url) ||
          "";
        if (path) {
          const id =
            (typeof rec.id === "string" && rec.id.toLowerCase()) ||
            (typeof rec.name === "string" && rec.name.toLowerCase()) ||
            stemFromPath(path);
          const versioned = withCacheRev(path, rev);
          avatars[id] = versioned;
          avatarList.push(versioned);
        }
      }
    }
  } else if (rawAvatars && typeof rawAvatars === "object") {
    for (const [k, v] of Object.entries(rawAvatars as Record<string, unknown>)) {
      const path =
        typeof v === "string"
          ? v
          : v && typeof v === "object" && typeof (v as Record<string, unknown>).path === "string"
            ? ((v as Record<string, unknown>).path as string)
            : "";
      if (path) {
        const versioned = withCacheRev(path, rev);
        avatars[k.toLowerCase()] = versioned;
        avatarList.push(versioned);
      }
    }
  }

  const props: Record<string, string> = {};
  const rawProps = obj.props;
  if (Array.isArray(rawProps)) {
    for (const item of rawProps) {
      if (typeof item === "string") {
        props[stemFromPath(item)] = withCacheRev(item, rev);
      } else if (item && typeof item === "object") {
        const rec = item as Record<string, unknown>;
        const path =
          (typeof rec.path === "string" && rec.path) ||
          (typeof rec.file === "string" && rec.file) ||
          (typeof rec.url === "string" && rec.url) ||
          "";
        if (path) {
          const id =
            (typeof rec.id === "string" && rec.id.toLowerCase()) ||
            (typeof rec.name === "string" && rec.name.toLowerCase()) ||
            stemFromPath(path);
          props[id] = withCacheRev(path, rev);
        }
      }
    }
  } else if (rawProps && typeof rawProps === "object") {
    for (const [k, v] of Object.entries(rawProps as Record<string, unknown>)) {
      const path =
        typeof v === "string"
          ? v
          : v && typeof v === "object" && typeof (v as Record<string, unknown>).path === "string"
            ? ((v as Record<string, unknown>).path as string)
            : "";
      if (path) props[k.toLowerCase()] = withCacheRev(path, rev);
    }
  }

  const textures: Record<string, TextureSetManifest> = {};
  const rawTextures = obj.textures;
  if (rawTextures && typeof rawTextures === "object" && !Array.isArray(rawTextures)) {
    for (const [k, v] of Object.entries(rawTextures as Record<string, unknown>)) {
      if (v && typeof v === "object") {
        const rec = v as Record<string, unknown>;
        textures[k.toLowerCase()] = {
          color:
            (typeof rec.color === "string" && rec.color) ||
            (typeof rec.diffuse === "string" && rec.diffuse) ||
            (typeof rec.albedo === "string" && rec.albedo) ||
            (typeof rec.map === "string" && rec.map) ||
            undefined,
          normal:
            (typeof rec.normal === "string" && rec.normal) ||
            (typeof rec.normalMap === "string" && rec.normalMap) ||
            undefined,
          roughness:
            (typeof rec.roughness === "string" && rec.roughness) ||
            (typeof rec.roughnessMap === "string" && rec.roughnessMap) ||
            undefined,
          bump: typeof rec.bump === "string" ? rec.bump : undefined,
          ao: typeof rec.ao === "string" ? rec.ao : undefined,
        };
      }
    }
  }

  let hdri: string | undefined;
  let hdris: StudioManifest["hdris"];
  if (typeof obj.hdri === "string") {
    hdri = withCacheRev(obj.hdri, rev);
  }
  if (Array.isArray(obj.hdris) && typeof obj.hdris[0] === "string") {
    if (!hdri) hdri = withCacheRev(obj.hdris[0], rev);
  } else if (obj.hdris && typeof obj.hdris === "object") {
    const rec = obj.hdris as Record<string, unknown>;
    const parsed: Partial<Record<StudioAtmosphere, string>> = {};
    for (const k of ["morning", "golden", "night"] as const) {
      if (typeof rec[k] === "string") parsed[k] = withCacheRev(rec[k] as string, rev);
    }
    if (Object.keys(parsed).length > 0) {
      hdris = parsed;
    }
    if (!hdri) {
      const first = Object.values(rec).find((v) => typeof v === "string");
      if (typeof first === "string") hdri = withCacheRev(first, rev);
    }
  }

  const animations: Record<string, string> = {};
  if (obj.animations && typeof obj.animations === "object" && !Array.isArray(obj.animations)) {
    for (const [k, v] of Object.entries(obj.animations as Record<string, unknown>)) {
      if (typeof v === "string") animations[k.toLowerCase()] = withCacheRev(v, rev);
    }
  }

  return { avatars, avatarList, props, animations, textures, hdri, hdris };
}

export function createGLTFLoader(): GLTFLoader {
  const loader = new GLTFLoader();
  const draco = new DRACOLoader();
  draco.setDecoderPath("/studio/draco/");
  loader.setDRACOLoader(draco);
  return loader;
}

const REPEAT_CONFIG: Record<StudioMaterialKey, [number, number]> = {
  oak_floor: [8.5, 8.0],
  walnut: [1.6, 1.2],
  brick: [6.0, 2.2],
  travertine: [4.6, 4.4],
  plaster: [4.2, 2.2],
  concrete: [3.8, 2.4],
  slate: [4.2, 3.8],
  leather: [2.0, 2.0],
  timber: [3.5, 1.0],
};

function configureLoadedTexture(
  tex: THREE.Texture,
  repeatX: number,
  repeatY: number,
  isColor: boolean
) {
  tex.wrapS = THREE.RepeatWrapping;
  tex.wrapT = THREE.RepeatWrapping;
  tex.repeat.set(repeatX, repeatY);
  tex.anisotropy = 16;
  tex.colorSpace = isColor ? THREE.SRGBColorSpace : THREE.NoColorSpace;
  tex.needsUpdate = true;
}

export const StudioAssetProvider: React.FC<{
  /** Empty while useStageData doesn't know the address yet: nothing loads. */
  assetsUrl: string;
  children: React.ReactNode;
}> = ({ assetsUrl, children }) => {
  // Build rich procedural PBR maps immediately so the very first frame looks sunlit & architectural
  const proceduralMaterials = useMemo<Record<StudioMaterialKey, PBRMaterialMaps>>(
    () => ({
      oak_floor: createOakFloorMaps(8.5, 8.0),
      walnut: createWalnutMaps(1.6, 1.2),
      brick: createBrickMaps(6.0, 2.2),
      travertine: createTravertineMaps(4.6, 4.4),
      plaster: createPlasterMaps(4.2, 2.2),
      concrete: createTravertineMaps(3.8, 2.4),
      slate: createSlateMaps(4.2, 3.8),
      leather: createLeatherMaps(2, 2),
      timber: createTimberMaps(3.5, 1),
    }),
    []
  );

  const [manifest, setManifest] = useState<StudioManifest>(EMPTY_MANIFEST);
  const [materials, setMaterials] =
    useState<Record<StudioMaterialKey, PBRMaterialMaps>>(proceduralMaterials);
  const [props, setProps] = useState<Record<string, THREE.Group>>({});
  const [hdriTexture, setHdriTexture] = useState<THREE.DataTexture | null>(null);
  const [hdriTextures, setHdriTextures] = useState<
    Partial<Record<StudioAtmosphere, THREE.DataTexture>>
  >({});

  // 1. Fetch manifest.json ONCE — never spam 404s for assets that aren't in the manifest.
  // Cache-bust query (?v=2) ensures returning browsers pick up updated manifests even if
  // an earlier release served manifest.json with long-lived immutable caching.
  useEffect(() => {
    if (!assetsUrl) return;
    const controller = new AbortController();
    const manifestUrl = joinAssetUrl(assetsUrl, "manifest.json?v=2");
    fetch(manifestUrl, { signal: controller.signal })
      .then((res) => {
        if (!res.ok) return null;
        const ct = res.headers.get("content-type") || "";
        if (!ct.includes("json")) return null;
        return res.json();
      })
      .then((json) => {
        if (json) setManifest(normalizeManifest(json));
      })
      .catch(() => {
        // Manifest absent — procedural PBR & fallbacks handle everything seamlessly
      });
    return () => controller.abort();
  }, [assetsUrl]);

  // 2. Load Poly Haven PBR texture sets listed in manifest.textures
  useEffect(() => {
    const entries = Object.entries(manifest.textures);
    if (entries.length === 0) return;

    let cancelled = false;
    const texLoader = new THREE.TextureLoader();

    const loadTex = (rel: string | undefined, rx: number, ry: number, isColor: boolean) =>
      new Promise<THREE.Texture | undefined>((resolve) => {
        if (!rel) return resolve(undefined);
        texLoader.load(
          joinAssetUrl(assetsUrl, rel),
          (t) => {
            configureLoadedTexture(t, rx, ry, isColor);
            resolve(t);
          },
          undefined,
          () => resolve(undefined)
        );
      });

    (async () => {
      const updates: Partial<Record<StudioMaterialKey, PBRMaterialMaps>> = {};
      for (const [key, set] of entries) {
        if (!(key in proceduralMaterials)) continue;
        const matKey = key as StudioMaterialKey;
        const [rx, ry] = REPEAT_CONFIG[matKey];
        const [colorTex, normalTex, roughTex] = await Promise.all([
          loadTex(set.color, rx, ry, true),
          loadTex(set.normal, rx, ry, false),
          loadTex(set.roughness, rx, ry, false),
        ]);
        if (cancelled) return;
        if (colorTex) {
          updates[matKey] = {
            map: colorTex,
            normalMap: normalTex,
            roughnessMap: roughTex,
          };
        }
      }
      if (!cancelled && Object.keys(updates).length > 0) {
        setMaterials((prev) => ({ ...prev, ...updates }));
      }
    })();

    return () => {
      cancelled = true;
    };
  }, [manifest.textures, assetsUrl, proceduralMaterials]);

  // 3. Load Studio HDRIs (default + per-atmosphere overrides) if listed in manifest
  useEffect(() => {
    const targets: Partial<Record<StudioAtmosphere, string>> = {
      ...(manifest.hdri ? { morning: manifest.hdri } : {}),
      ...(manifest.hdris ?? {}),
    };
    const entries = (Object.entries(targets) as Array<[StudioAtmosphere, string | undefined]>).filter(
      (e): e is [StudioAtmosphere, string] => Boolean(e[1])
    );
    if (entries.length === 0) {
      setHdriTexture(null);
      setHdriTextures({});
      return;
    }

    let cancelled = false;
    let committed = false;
    const rgbe = new RGBELoader();
    const byUrl = new Map<string, THREE.DataTexture>();
    const uniqueUrls = Array.from(new Set(entries.map(([, rel]) => rel)));

    Promise.all(
      uniqueUrls.map(
        (rel) =>
          new Promise<void>((resolve) => {
            rgbe.load(
              joinAssetUrl(assetsUrl, rel),
              (tex) => {
                if (cancelled) {
                  tex.dispose();
                  resolve();
                  return;
                }
                tex.mapping = THREE.EquirectangularReflectionMapping;
                byUrl.set(rel, tex);
                resolve();
              },
              undefined,
              () => resolve()
            );
          })
      )
    ).then(() => {
      if (cancelled) return;
      const loaded: Partial<Record<StudioAtmosphere, THREE.DataTexture>> = {};
      for (const [atmo, rel] of entries) {
        const tex = byUrl.get(rel);
        if (tex) loaded[atmo] = tex;
      }
      committed = true;
      setHdriTextures(loaded);
      setHdriTexture(loaded.morning ?? Object.values(loaded)[0] ?? null);
    });

    return () => {
      cancelled = true;
      if (!committed) {
        for (const tex of byUrl.values()) tex.dispose();
      }
    };
  }, [manifest.hdri, manifest.hdris, assetsUrl]);

  // Dispose superseded/unmounted HDRI textures after React commits replacement textures
  useEffect(() => {
    return () => {
      for (const tex of new Set(Object.values(hdriTextures))) {
        tex?.dispose();
      }
    };
  }, [hdriTextures]);

  // 4. Load optional hero .glb props listed in manifest.props
  useEffect(() => {
    const entries = Object.entries(manifest.props);
    if (entries.length === 0) return;

    let cancelled = false;
    const loader = createGLTFLoader();

    (async () => {
      const loaded: Record<string, THREE.Group> = {};
      await Promise.all(
        entries.map(
          ([key, rel]) =>
            new Promise<void>((resolve) => {
              loader.load(
                joinAssetUrl(assetsUrl, rel),
                (gltf) => {
                  if (cancelled) return resolve();
                  const root = gltf.scene;
                  root.traverse((obj) => {
                    if ((obj as THREE.Mesh).isMesh) {
                      const mesh = obj as THREE.Mesh;
                      mesh.castShadow = true;
                      mesh.receiveShadow = true;
                    }
                  });
                  // Ground prop so its bounding box sits cleanly on y = 0
                  const box = new THREE.Box3().setFromObject(root);
                  const center = new THREE.Vector3();
                  box.getCenter(center);
                  root.position.set(-center.x, -box.min.y, -center.z);
                  const wrapper = new THREE.Group();
                  wrapper.add(root);
                  loaded[key] = wrapper;
                  resolve();
                },
                undefined,
                () => resolve()
              );
            })
        )
      );
      if (!cancelled && Object.keys(loaded).length > 0) {
        setProps(loaded);
      }
    })();

    return () => {
      cancelled = true;
    };
  }, [manifest.props, assetsUrl]);

  const value = useMemo<StudioAssetsContextValue>(
    () => ({
      assetsUrl,
      manifest,
      materials,
      props,
      hdriTexture,
      hdriTextures,
    }),
    [assetsUrl, manifest, materials, props, hdriTexture, hdriTextures]
  );

  return (
    <StudioAssetsContext.Provider value={value}>
      {children}
    </StudioAssetsContext.Provider>
  );
};

/**
 * Helper component to render a cloned manifest .glb/.gltf prop scaled to
 * targetHeight, checking an ordered list of manifest keys (e.g. ["office_chair", "chair"])
 * and falling back cleanly to children if none is loaded yet.
 */
export const OptionalGLBProp: React.FC<{
  name: string | string[];
  targetHeight: number;
  position?: [number, number, number];
  rotation?: [number, number, number];
  fallback: React.ReactNode;
}> = ({ name, targetHeight, position = [0, 0, 0], rotation = [0, 0, 0], fallback }) => {
  const { props } = useStudioAssets();
  const keys = Array.isArray(name) ? name : [name];
  const template = keys.map((k) => props[k]).find(Boolean);

  const cloned = useMemo(() => {
    if (!template) return null;
    const clone = template.clone(true);
    const box = new THREE.Box3().setFromObject(clone);
    const size = new THREE.Vector3();
    box.getSize(size);
    if (size.y > 0.001) {
      const s = targetHeight / size.y;
      clone.scale.setScalar(s);
    }
    return clone;
  }, [template, targetHeight]);

  if (!cloned) return <>{fallback}</>;
  return <primitive object={cloned} position={position} rotation={rotation} />;
};

/** Shared promise-cached avatar GLTF loader so duplicate avatars parse only once. */
const avatarGltfCache = new Map<
  string,
  Promise<{ scene: THREE.Group; animations: THREE.AnimationClip[] } | null>
>();

export function loadCachedAvatarGLTF(
  baseUrl: string,
  relPath: string
): Promise<{ scene: THREE.Group; animations: THREE.AnimationClip[] } | null> {
  const url = joinAssetUrl(baseUrl, relPath);
  const existing = avatarGltfCache.get(url);
  if (existing) return existing;

  const loader = createGLTFLoader();
  const p = new Promise<{ scene: THREE.Group; animations: THREE.AnimationClip[] } | null>(
    (resolve) => {
      loader.load(
        url,
        (gltf) => resolve({ scene: gltf.scene, animations: gltf.animations || [] }),
        undefined,
        () => resolve(null)
      );
    }
  );
  avatarGltfCache.set(url, p);
  return p;
}
