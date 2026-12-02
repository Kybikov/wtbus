"use client"

import { useEffect, useRef, useState } from "react"
import { RotateCcw, RotateCw, Pause, Play } from "lucide-react"
import type * as Three from "three"
import styles from "./vivat-landing.module.css"

export type VivatVehicle = "crafter" | "sprinter"

/** Original low-poly fleet illustration, not manufacturer CAD or a seat plan. */
export function VivatScene({ vehicle }: { vehicle: VivatVehicle }) {
  const mount = useRef<HTMLDivElement>(null)
  const controls = useRef<{
    rotate: (amount: number) => void
    pause: (value: boolean) => void
  } | null>(null)
  const [ready, setReady] = useState(false)
  const [failed, setFailed] = useState(false)
  const [paused, setPaused] = useState(false)

  useEffect(() => {
    const host = mount.current
    if (!host) return
    let disposed = false
    let cleanup = () => {}
    let idle: ReturnType<typeof setTimeout> | undefined
    const reduced = window.matchMedia("(prefers-reduced-motion: reduce)")
    const connection = (
      navigator as Navigator & { connection?: { saveData?: boolean } }
    ).connection
    // Data-saving visitors retain the typography-led poster until they opt in.
    let loading = false
    async function start() {
      if (loading || disposed || !host) return
      loading = true
      try {
        const [T, { RoundedBoxGeometry }] = await Promise.all([
          import("three"),
          import("three/addons/geometries/RoundedBoxGeometry.js"),
        ])
        if (disposed) return
        const mobile = host.clientWidth < 650
        const renderer = new T.WebGLRenderer({
          alpha: true,
          antialias: !mobile,
          powerPreference: "low-power",
        })
        renderer.setPixelRatio(
          Math.min(window.devicePixelRatio || 1, mobile ? 1.25 : 1.6)
        )
        renderer.outputColorSpace = T.SRGBColorSpace
        renderer.toneMapping = T.ACESFilmicToneMapping
        renderer.toneMappingExposure = 1.35
        renderer.setClearColor(0x000000, 0)
        renderer.domElement.setAttribute("aria-hidden", "true")
        host.appendChild(renderer.domElement)
        const scene = new T.Scene()
        const camera = new T.PerspectiveCamera(33, 1, 0.1, 80)
        camera.position.set(9.8, 5.2, 11.6)
        camera.lookAt(0, 1.1, 0)
        scene.add(new T.HemisphereLight(0xfff8ea, 0x474848, 3.2))
        const key = new T.DirectionalLight(0xffe6bd, 5.5)
        key.position.set(3, 8, 5)
        scene.add(key)
        const rim = new T.DirectionalLight(0xc0e4ff, 3.8)
        rim.position.set(-5, 5, -4)
        scene.add(rim)
        const fill = new T.DirectionalLight(0xffffff, 1.5)
        fill.position.set(5, 1, -3)
        scene.add(fill)

        const van = new T.Group()
        van.position.y = -0.02
        scene.add(van)
        const paint = new T.MeshStandardMaterial({
          color: vehicle === "crafter" ? 0xe5cc8d : 0xece7dd,
          metalness: 0.48,
          roughness: 0.32,
        })
        const black = new T.MeshStandardMaterial({
          color: 0x151b21,
          roughness: 0.46,
          metalness: 0.25,
        })
        const trim = new T.MeshStandardMaterial({
          color: 0x080c10,
          roughness: 0.7,
        })
        const glass = new T.MeshStandardMaterial({
          color: 0x253d46,
          metalness: 0.65,
          roughness: 0.17,
          side: T.DoubleSide,
        })
        const gold = new T.MeshStandardMaterial({
          color: 0xe6b340,
          metalness: 0.5,
          roughness: 0.3,
        })
        const chrome = new T.MeshStandardMaterial({
          color: 0xb9c0c2,
          metalness: 0.8,
          roughness: 0.22,
        })
        const rubber = new T.MeshStandardMaterial({
          color: 0x111315,
          roughness: 0.95,
        })
        const lamp = new T.MeshStandardMaterial({
          color: 0xfff5d6,
          emissive: 0xffeac3,
          emissiveIntensity: 1.4,
        })
        const red = new T.MeshStandardMaterial({
          color: 0xc42c24,
          emissive: 0x89100b,
          emissiveIntensity: 0.5,
        })
        const geometries = new Set<Three.BufferGeometry>()
        const textures = new Set<Three.Texture>()
        const materials = new Set<Three.Material>([
          paint,
          black,
          trim,
          glass,
          gold,
          chrome,
          rubber,
          lamp,
          red,
        ])
        const length = vehicle === "crafter" ? 6.7 : 6.35
        const rear = -length / 2
        const nose = length / 2

        function box(
          w: number,
          h: number,
          d: number,
          x: number,
          y: number,
          z: number,
          material: Three.Material,
          radius = 0.03,
          parent: Three.Group = van
        ) {
          const geometry = new RoundedBoxGeometry(
            w,
            h,
            d,
            2,
            Math.min(radius, w / 3, h / 3, d / 3)
          )
          geometries.add(geometry)
          const mesh = new T.Mesh(geometry, material)
          mesh.position.set(x, y, z)
          parent.add(mesh)
          return mesh
        }
        function quad(points: number[], material: Three.Material) {
          const geometry = new T.BufferGeometry()
          geometry.setAttribute(
            "position",
            new T.Float32BufferAttribute(points, 3)
          )
          geometry.setIndex([0, 1, 2, 0, 2, 3])
          geometry.computeVertexNormals()
          geometries.add(geometry)
          const mesh = new T.Mesh(geometry, material)
          van.add(mesh)
          return mesh
        }

        // A high-roof passenger conversion: rounded cargo body and tapered cabin.
        box(2.12, 1.42, length - 0.23, 0, 1.17, -0.02, paint, 0.17)
        box(2.03, 1.38, length - 1.35, 0, 2.12, -0.56, paint, 0.18)
        box(1.95, 0.21, length - 1.4, 0, 2.83, -0.56, paint, 0.09)
        box(2.1, 0.24, length - 0.2, 0, 0.6, -0.03, trim, 0.05)
        box(2.03, 0.33, 1.03, 0, 1.56, nose - 0.52, paint, 0.12)
        const windshieldTop = nose - 1.16
        const windshieldBottom = nose - 0.41
        quad(
          [
            -0.94,
            1.72,
            windshieldBottom,
            0.94,
            1.72,
            windshieldBottom,
            0.9,
            2.65,
            windshieldTop,
            -0.9,
            2.65,
            windshieldTop,
          ],
          glass
        )
        // Windshield frame and wipers.
        for (const sign of [-1, 1]) {
          const frame = box(
            0.08,
            1.25,
            0.08,
            sign * 0.965,
            2.16,
            nose - 0.77,
            paint
          )
          frame.rotation.x = -0.67
          const wiper = box(
            0.69,
            0.025,
            0.028,
            sign * 0.43,
            1.79,
            nose - 0.44,
            trim,
            0.005
          )
          wiper.rotation.z = sign * 0.07
        }
        box(1.84, 0.06, 0.1, 0, 2.68, windshieldTop - 0.01, paint)
        for (const sign of [-1, 1]) {
          // Side windows carry broad sky reflections, separated by real pillars.
          for (let i = 0; i < 3; i++) {
            box(
              0.025,
              0.82,
              1.27,
              sign * 1.023,
              2.22,
              rear + 0.89 + i * 1.43,
              glass,
              0.01
            )
          }
          const zBack = nose - 2.0
          const sidePoints =
            sign > 0
              ? [
                  1.029,
                  1.83,
                  nose - 0.43,
                  1.029,
                  2.63,
                  nose - 1.2,
                  1.029,
                  2.63,
                  zBack,
                  1.029,
                  1.83,
                  zBack,
                ]
              : [
                  -1.029,
                  1.83,
                  zBack,
                  -1.029,
                  2.63,
                  zBack,
                  -1.029,
                  2.63,
                  nose - 1.2,
                  -1.029,
                  1.83,
                  nose - 0.43,
                ]
          quad(sidePoints, glass)
          box(0.03, 0.055, length - 0.52, sign * 1.067, 1.64, -0.08, gold)
          box(0.03, 0.05, length - 0.52, sign * 1.067, 0.96, -0.08, black)
          box(0.035, 0.94, 0.02, sign * 1.07, 1.2, nose - 1.98, trim, 0.003)
          box(0.035, 0.04, 0.28, sign * 1.09, 1.59, nose - 1.8, trim)
          box(0.035, 0.04, 0.28, sign * 1.09, 1.59, 0.05, trim)
          box(0.4, 0.07, 0.07, sign * 1.18, 1.9, nose - 0.68, black)
          box(0.2, 0.35, 0.24, sign * 1.39, 2.0, nose - 0.68, black, 0.06)
          box(0.021, 0.27, 0.17, sign * 1.5, 2.0, nose - 0.68, chrome)
          box(0.18, 0.22, 0.08, sign * 0.82, 0.76, nose - 0.01, lamp)
          box(0.2, 0.75, 0.06, sign * 0.91, 1.57, rear - 0.027, red, 0.025)
        }
        // Front end differs without using licensed manufacturer emblems.
        box(
          1.48,
          vehicle === "crafter" ? 0.43 : 0.51,
          0.12,
          0,
          1.16,
          nose + 0.015,
          black,
          0.045
        )
        for (let i = 0; i < (vehicle === "crafter" ? 4 : 3); i++) {
          box(
            1.35,
            0.025,
            0.025,
            0,
            1.01 + i * 0.09,
            nose + 0.085,
            chrome,
            0.005
          )
        }
        box(0.56, 0.15, 0.06, -0.75, 1.49, nose + 0.02, lamp)
        box(0.56, 0.15, 0.06, 0.75, 1.49, nose + 0.02, lamp)
        box(0.56, 0.13, 0.035, 0, 0.83, nose + 0.11, paint)
        box(2.08, 0.25, 0.26, 0, 0.62, nose - 0.03, trim, 0.07)
        box(0.025, 1.65, 0.03, 0, 1.69, rear - 0.06, trim)
        box(1.7, 0.72, 0.035, 0, 2.23, rear - 0.04, glass)

        for (const z of [rear + 1.18, nose - 1.04])
          for (const sign of [-1, 1]) {
            const wheel = new T.Group()
            wheel.position.set(sign * 1.04, 0.56, z)
            van.add(wheel)
            const tireGeometry = new T.CylinderGeometry(0.49, 0.49, 0.24, 24)
            geometries.add(tireGeometry)
            const tire = new T.Mesh(tireGeometry, rubber)
            tire.rotation.z = Math.PI / 2
            wheel.add(tire)
            const rimGeometry = new T.CylinderGeometry(0.31, 0.31, 0.255, 24)
            geometries.add(rimGeometry)
            const wheelRim = new T.Mesh(rimGeometry, chrome)
            wheelRim.rotation.z = Math.PI / 2
            wheel.add(wheelRim)
            const hubGeometry = new T.CylinderGeometry(0.12, 0.12, 0.28, 16)
            geometries.add(hubGeometry)
            const hub = new T.Mesh(hubGeometry, black)
            hub.rotation.z = Math.PI / 2
            wheel.add(hub)
            for (let k = 0; k < 6; k++) {
              const spoke = box(0.28, 0.045, 0.35, 0, 0, 0, trim, 0.007, wheel)
              spoke.rotation.x = (k / 6) * Math.PI
            }
            box(0.04, 0.19, 0.76, sign * 1.095, 1.02, z, trim)
          }

        // One tiny original canvas texture replaces external livery/model downloads.
        const decal = document.createElement("canvas")
        decal.width = 512
        decal.height = 128
        const context = decal.getContext("2d")
        if (context) {
          context.clearRect(0, 0, 512, 128)
          context.fillStyle = "#171b1b"
          context.font = "900 88px sans-serif"
          context.textAlign = "center"
          context.fillText("VIVAT BUS", 256, 91)
          const texture = new T.CanvasTexture(decal)
          texture.colorSpace = T.SRGBColorSpace
          textures.add(texture)
          const decalMat = new T.MeshBasicMaterial({
            map: texture,
            transparent: true,
            depthWrite: false,
          })
          materials.add(decalMat)
          for (const sign of [-1, 1]) {
            const geometry = new T.PlaneGeometry(2.6, 0.65)
            geometries.add(geometry)
            const mesh = new T.Mesh(geometry, decalMat)
            mesh.rotation.y = (sign * Math.PI) / 2
            mesh.position.set(sign * 1.071, 1.29, -0.65)
            van.add(mesh)
          }
        }

        // Soft baked contact shadow: no per-frame shadow maps or post-processing.
        const shadowCanvas = document.createElement("canvas")
        shadowCanvas.width = 128
        shadowCanvas.height = 128
        const shadowContext = shadowCanvas.getContext("2d")
        if (shadowContext) {
          const gradient = shadowContext.createRadialGradient(
            64,
            64,
            8,
            64,
            64,
            64
          )
          gradient.addColorStop(0, "rgba(0,0,0,.7)")
          gradient.addColorStop(0.55, "rgba(0,0,0,.35)")
          gradient.addColorStop(1, "rgba(0,0,0,0)")
          shadowContext.fillStyle = gradient
          shadowContext.fillRect(0, 0, 128, 128)
          const texture = new T.CanvasTexture(shadowCanvas)
          textures.add(texture)
          const material = new T.MeshBasicMaterial({
            map: texture,
            transparent: true,
            depthWrite: false,
          })
          materials.add(material)
          const geometry = new T.PlaneGeometry(5.5, 10.1)
          geometries.add(geometry)
          const shadow = new T.Mesh(geometry, material)
          shadow.rotation.x = -Math.PI / 2
          shadow.position.y = 0.015
          scene.add(shadow)
        }
        const roadMat = new T.MeshStandardMaterial({
          color: 0x34362f,
          roughness: 1,
        })
        materials.add(roadMat)
        const roadGeometry = new T.CylinderGeometry(6.7, 6.7, 0.1, 64)
        geometries.add(roadGeometry)
        const road = new T.Mesh(roadGeometry, roadMat)
        road.scale.set(0.75, 1, 1)
        road.position.y = -0.08
        scene.add(road)
        const lineMat = new T.MeshBasicMaterial({ color: 0xc49b48 })
        materials.add(lineMat)
        const ringGeometry = new T.RingGeometry(5.85, 5.88, 96)
        geometries.add(ringGeometry)
        const ring = new T.Mesh(ringGeometry, lineMat)
        ring.rotation.x = -Math.PI / 2
        ring.scale.set(0.75, 1, 1)
        ring.position.y = -0.019
        scene.add(ring)

        let frame = 0
        let active = true
        let userPaused = false
        let targetRotation = -0.32
        let currentRotation = reduced.matches ? targetRotation : -0.8
        let pointerX = 0
        let pointerY = 0
        let currentY = 0
        let scrollOffset = 0
        let lastRender = 0
        let slowFrames = 0
        let lastTime = 0
        function render(time: number) {
          frame = 0
          if (disposed || !active || document.hidden) return
          const duration = lastTime ? time - lastTime : 16
          lastTime = time
          const allowMotion = !reduced.matches && !userPaused
          const goal =
            targetRotation +
            (allowMotion ? pointerX * 0.15 + scrollOffset * 0.12 : 0)
          const blend = allowMotion
            ? 1 - Math.exp(-Math.min(duration, 64) / 100)
            : 1
          currentRotation += (goal - currentRotation) * blend
          currentY += ((allowMotion ? pointerY * 0.05 : 0) - currentY) * blend
          van.rotation.y = currentRotation
          van.rotation.x = currentY
          renderer.render(scene, camera)
          const frameCost = performance.now() - time
          if (frameCost > 24 && ++slowFrames > 12) {
            renderer.setPixelRatio(1)
            slowFrames = 0
          }
          lastRender = time
          if (
            Math.abs(goal - currentRotation) > 0.0005 ||
            Math.abs((allowMotion ? pointerY * 0.05 : 0) - currentY) > 0.0005
          ) {
            frame = requestAnimationFrame(render)
          }
        }
        function requestRender() {
          if (!frame && active && !document.hidden && !disposed) {
            if (performance.now() - lastRender > 100) lastTime = 0
            frame = requestAnimationFrame(render)
          }
        }
        function resize() {
          if (!host || disposed) return
          const width = host.clientWidth
          const height = host.clientHeight
          if (!width || !height) return
          renderer.setSize(width, height)
          camera.aspect = width / height
          camera.position.set(9.8, 5.2, 11.6)
          camera.position.multiplyScalar(width < 550 ? 1.22 : 1)
          camera.lookAt(0, 1.1, 0)
          camera.updateProjectionMatrix()
          requestRender()
        }
        const observer = new ResizeObserver(resize)
        observer.observe(host)
        const visibility = new IntersectionObserver(
          ([entry]) => {
            active = entry.isIntersecting
            if (active) requestRender()
            else {
              cancelAnimationFrame(frame)
              frame = 0
            }
          },
          { threshold: 0.01 }
        )
        visibility.observe(host)
        const onVisibility = () => {
          if (document.hidden) {
            cancelAnimationFrame(frame)
            frame = 0
          } else requestRender()
        }
        const onPointer = (event: PointerEvent) => {
          if (event.pointerType !== "mouse" || reduced.matches || userPaused)
            return
          const bounds = host.getBoundingClientRect()
          pointerX = (event.clientX - bounds.left) / bounds.width - 0.5
          pointerY = (event.clientY - bounds.top) / bounds.height - 0.5
          requestRender()
        }
        const onLeave = () => {
          pointerX = 0
          pointerY = 0
          requestRender()
        }
        const onScroll = () => {
          if (!active || reduced.matches || userPaused) return
          scrollOffset = Math.min(
            1,
            Math.max(0, -host.getBoundingClientRect().top / host.clientHeight)
          )
          requestRender()
        }
        const onContextLost = (event: Event) => {
          event.preventDefault()
          cancelAnimationFrame(frame)
          frame = 0
          setFailed(true)
          setReady(false)
        }
        document.addEventListener("visibilitychange", onVisibility)
        window.addEventListener("scroll", onScroll, { passive: true })
        reduced.addEventListener("change", requestRender)
        host.addEventListener("pointermove", onPointer, { passive: true })
        host.addEventListener("pointerleave", onLeave)
        renderer.domElement.addEventListener("webglcontextlost", onContextLost)
        controls.current = {
          rotate: (amount) => {
            targetRotation += amount
            requestRender()
          },
          pause: (value) => {
            userPaused = value
            requestRender()
          },
        }
        resize()
        setReady(true)
        setFailed(false)
        cleanup = () => {
          cancelAnimationFrame(frame)
          observer.disconnect()
          visibility.disconnect()
          document.removeEventListener("visibilitychange", onVisibility)
          window.removeEventListener("scroll", onScroll)
          reduced.removeEventListener("change", requestRender)
          host.removeEventListener("pointermove", onPointer)
          host.removeEventListener("pointerleave", onLeave)
          renderer.domElement.removeEventListener(
            "webglcontextlost",
            onContextLost
          )
          geometries.forEach((geometry) => geometry.dispose())
          materials.forEach((material) => material.dispose())
          textures.forEach((texture) => texture.dispose())
          renderer.dispose()
          renderer.domElement.remove()
          controls.current = null
        }
      } catch {
        if (!disposed) {
          setFailed(true)
          setReady(false)
        }
      }
    }
    const enter = new IntersectionObserver(
      ([entry]) => {
        if (entry.isIntersecting && !connection?.saveData) {
          // Let text and search paint first; loading a decorative scene is never critical.
          idle = setTimeout(() => {
            void start()
          }, 120)
          enter.disconnect()
        }
      },
      { rootMargin: "100px" }
    )
    enter.observe(host)
    const load = () => {
      void start()
    }
    host.addEventListener("vivat-load-scene", load)
    return () => {
      disposed = true
      clearTimeout(idle)
      enter.disconnect()
      host.removeEventListener("vivat-load-scene", load)
      cleanup()
    }
  }, [vehicle])

  return (
    <div className={styles.sceneWrapper}>
      <div
        className={styles.sceneMount}
        ref={mount}
        role="img"
        aria-label={`Об’ємна ілюстрація мікроавтобуса ${vehicle === "crafter" ? "Volkswagen Crafter" : "Mercedes-Benz Sprinter"} у кольорах Vivatbus`}
      />
      {!ready && (
        <div className={styles.sceneFallback}>
          <strong>{vehicle === "crafter" ? "Crafter" : "Sprinter"}</strong>
          <p>Ваш наступний маршрут починається тут.</p>
          {!failed && (
            <button
              type="button"
              onClick={() =>
                mount.current?.dispatchEvent(new Event("vivat-load-scene"))
              }
            >
              Переглянути в 3D <RotateCw size={16} />
            </button>
          )}
        </div>
      )}
      {ready && !failed && (
        <div className={styles.sceneControls} aria-label="Ракурс автомобіля">
          <button
            type="button"
            aria-label="Повернути автомобіль ліворуч"
            onClick={() => controls.current?.rotate(-Math.PI / 4)}
          >
            <RotateCcw size={17} />
          </button>
          <button
            type="button"
            aria-label={paused ? "Увімкнути рух сцени" : "Зупинити рух сцени"}
            aria-pressed={paused}
            onClick={() => {
              const next = !paused
              setPaused(next)
              controls.current?.pause(next)
            }}
          >
            {paused ? <Play size={15} /> : <Pause size={15} />}
          </button>
          <button
            type="button"
            aria-label="Повернути автомобіль праворуч"
            onClick={() => controls.current?.rotate(Math.PI / 4)}
          >
            <RotateCw size={17} />
          </button>
        </div>
      )}
    </div>
  )
}
