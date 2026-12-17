import React, { useRef } from "react";
import { useFrame } from "@react-three/fiber";
import type { DirectionalLight } from "three";
import { Environment, Lightformer } from "@react-three/drei";
import { Bloom, EffectComposer, N8AO, ToneMapping } from "@react-three/postprocessing";
import { ToneMappingMode } from "postprocessing";
import { useStudioAssets } from "./AssetKit";

export const LightingAndEffects: React.FC = () => {
  const { hdriTexture } = useStudioAssets();
  const sun = useRef<DirectionalLight>(null);
  const nextShadow = useRef(0);

  // The sun and room are fixed. Only the actors move, so reuse the full-room
  // shadow map between updates, even while the camera pans and zooms.
  useFrame(({ clock }) => {
    if (sun.current && clock.elapsedTime >= nextShadow.current) {
      sun.current.shadow.needsUpdate = true;
      nextShadow.current = clock.elapsedTime + 1 / 24;
    }
  });

  return (
    <>
      {/* Keep the whole floor clear from the overhead camera. */}
      <color attach="background" args={["#ede5d6"]} />
      <fog attach="fog" args={["#ede5d6", 64, 90]} />

      {/* Real Poly Haven Studio HDRI if loaded, else procedural sunlit Lightformer Environment */}
      {hdriTexture ? (
        <Environment map={hdriTexture} environmentIntensity={0.76} />
      ) : (
        <Environment resolution={256} frames={1} environmentIntensity={0.78}>
          <Lightformer
            form="rect"
            intensity={3.2}
            color="#ffe9c2"
            scale={[14, 5, 1]}
            position={[-16, 2.8, 0]}
            rotation={[0, Math.PI / 2, 0]}
          />
          <Lightformer
            form="rect"
            intensity={2.5}
            color="#f5f8ff"
            scale={[16, 10, 1]}
            position={[0, 8, 0]}
            rotation={[Math.PI / 2, 0, 0]}
          />
          <Lightformer
            form="rect"
            intensity={1.7}
            color="#e7f2e0"
            scale={[10, 4.5, 1]}
            position={[16, 2.6, 3]}
            rotation={[0, -Math.PI / 2, 0]}
          />
          <Lightformer
            form="rect"
            intensity={0.8}
            color="#c89a6a"
            scale={[24, 16, 1]}
            position={[0, -4, 0]}
            rotation={[-Math.PI / 2, 0, 0]}
          />
        </Environment>
      )}

      {/* Light 1/6: Golden-morning directional sun pouring through the 5 tall west loft windows */}
      <directionalLight
        ref={sun}
        shadow-autoUpdate={false}
        position={[-19.5, 9.6, 6.4]}
        intensity={3.15}
        color="#fff1d6"
        castShadow
        shadow-mapSize={[2048, 2048]}
        shadow-camera-left={-17}
        shadow-camera-right={17}
        shadow-camera-top={12}
        shadow-camera-bottom={-12}
        shadow-camera-near={1}
        shadow-camera-far={48}
        shadow-bias={-0.0003}
        shadow-normalBias={0.026}
        shadow-radius={3}
      />

      {/* Light 2/6: Warm cream-sky / honey-oak floor hemisphere bounce */}
      <hemisphereLight args={["#f2f7ff", "#b48e70", 1.06]} />

      {/* Light 3/6: Loft central skylight daylight fill */}
      <pointLight
        position={[-4.2, 3.9, 1.4]}
        color="#fff6e6"
        intensity={2.6}
        distance={19}
        decay={1.6}
      />

      {/* Light 4/6: Café warm espresso amber pendant pool */}
      <pointLight
        position={[-10.2, 3.3, -5.2]}
        color="#ffd89c"
        intensity={2.4}
        distance={14}
        decay={1.7}
      />

      {/* Light 5/6: Conservatory crisp sunlit botanical atrium glow */}
      <pointLight
        position={[9.2, 3.9, 4.2]}
        color="#f6faee"
        intensity={2.4}
        distance={15}
        decay={1.6}
      />

      {/* Light 6/6: Ops Bay subtle cool telemetry accent fill */}
      <pointLight
        position={[9.4, 3.4, -4.7]}
        color="#b8d9df"
        intensity={1.9}
        distance={14}
        decay={1.7}
      />

      {/* Film-Grade Post-Processing: N8AO + gentle emissive Bloom + ACES Filmic */}
      <EffectComposer multisampling={4}>
        <N8AO
          aoRadius={0.65}
          intensity={1.32}
          distanceFalloff={0.8}
          halfRes
        />
        <Bloom
          mipmapBlur
          luminanceThreshold={1.08}
          intensity={0.3}
        />
        <ToneMapping mode={ToneMappingMode.ACES_FILMIC} />
      </EffectComposer>
    </>
  );
};
