import React from "react";
import { ContactShadows, Environment, Lightformer } from "@react-three/drei";
import { Bloom, EffectComposer, N8AO, ToneMapping } from "@react-three/postprocessing";
import { ToneMappingMode } from "postprocessing";
import { useStudioAssets } from "./AssetKit";

/**
 * Strictly capped 6-light architectural lighting rig for locked 60 FPS even with 30+ agents:
 * 1 directional golden morning sun (2048×2048 shadow map) + 1 hemisphere sky/oak bounce
 * + 4 zone fill lights (Loft, Café, Conservatory, Ops Bay).
 * Desk lamps, café pendants, and monitors contribute warm glow via emissive Bloom.
 */
export const LightingAndEffects: React.FC = () => {
  const { hdriTexture } = useStudioAssets();

  return (
    <>
      {/* Warm Architectural Digest studio backdrop & airy distant haze */}
      <color attach="background" args={["#ede5d6"]} />
      <fog attach="fog" args={["#ede5d6", 28, 56]} />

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
        position={[-19.5, 11.8, 4.2]}
        intensity={2.85}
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
      <hemisphereLight args={["#fffaf0", "#9c7c5a", 0.88]} />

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

      {/* Baked grounding shadows under islands, desks, chairs, and planters (frames=1 = zero per-frame cost!) */}
      <ContactShadows
        position={[0, 0.004, 0]}
        opacity={0.32}
        scale={34}
        blur={2.1}
        far={2.4}
        frames={1}
        color="#2a1d12"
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
