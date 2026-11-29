# AGENTS.md - Vexillum (repo raíz)

Este archivo gobierna cómo un agente de código (Claude Code) trabaja en el repositorio de **vexillum**. No confundir con el AGENTS.md de producto que vexillum scaffoldea en los proyectos del usuario: ese define el comportamiento del commander. Este define cómo se construye vexillum.

## Qué es vexillum

Orquestador de agentes de código por CLI, escrito en Go. Le hablás a un agente coordinador (commander) y despacha subagentes (soldiers) en paralelo, cada uno aislado en un git worktree (camp), que devuelven un PR (mission) o un reporte (scout). Un componente de supervisión (sentinel) vigila a los soldiers y despierta al commander solo cuando hace falta. Estado y config en `~/.vexillum/`.

Este repositorio no es solo el binario Go: también contiene `site/`, una app Next.js separada (marketing/docs, con su propio `package.json` y `pnpm-lock.yaml`) gobernada por `site/AGENTS.md`, y `skills/muster/`, un skill de Claude Code first-party que se distribuye dentro de este repo y que `vx doctor` reporta como instalado o no (ver `skills/muster/SKILL.md`). Las reglas de este archivo, en particular la sección siguiente, son sobre el binario Go; no aplican a esos dos.

## Reglas de arquitectura que no se relitigan

No las cambies ni propongas alternativas sin que el general lo pida explícitamente.

- **Lenguaje: Go.** No sugieras reescribir en otro lenguaje.
- **Distribución: binario por brew/curl**, multiplataforma. No introduzcas dependencias de runtime (Node, Python) en el camino de instalación.
- **Multi-harness: Claude Code, Pi, OpenCode y Antigravity (`agy`)**, elegido por perfil de modelo (`harness` en `models.json`; Claude Code es el default). El general levantó la regla anterior de "harness único" y aprobó sumar `agy` como cuarto harness (soldiers + commander con wake por push del sentinel; `doctor` advierte sobre login OAuth de consumidor sin bloquearlo). Se mantiene su espíritu: Go, sin dependencias de runtime en el camino de instalación (los harnesses son herramientas que vexillum orquesta y `doctor` verifica, no se instalan), y el binario solo hace plomería determinista (nada de ruteo ni razonamiento en Go). Los cuatro están implementados detrás de la interfaz `soldier.Harness` y el registro `soldier.HarnessFor`; hoy no queda ningún nombre reservado, y un nombre desconocido (o uno reservado sin implementación, si algún día lo hay) falla con un error claro. Bajo el backend `hc` opencode funciona solo en OpenCode 2.x, a través de un plugin de estado (OSC 7501) que vexillum embebe en el binario (`internal/opencodeosc`) y registra solo en la TUI de ese soldier; OpenCode 1.x no está soportado ahí y `dispatch` lo rechaza. Edición aprobada por el general.
- **Backend: herdr (la TUI) es el backend por defecto y el soportado. herdr-core (`hc`, la app de escritorio de Herdr) es un segundo backend experimental y una excepción acotada, aprobada por el general: se elige con `VX_BACKEND=hc` o se detecta solo dentro de una terminal de la app de Herdr, y en cualquier otro lado el default es la TUI.** tmux no está soportado. Regla de selección, una sola función determinista (`herdr.Select` en `internal/herdr/backend.go`, la usan todos los comandos): 1) `VX_BACKEND` seteado gana, exactamente como siempre (`hc`, o `herdr` para la TUI; un valor desconocido falla con un error claro); 2) sin `VX_BACKEND`, con `HC_TERMINAL_ID` seteado y sin `HERDR_PANE_ID` ni `HERDR_WORKSPACE_ID`: `hc`; 3) cualquier otro caso: la TUI, sin cambios (con variables `HC_*` y `HERDR_*` a la vez no se adivina: queda la TUI). Alcance de la excepción: una implementación más de `herdr.Client` y `herdr.Locator` (`internal/herdr/hc.go`), elegida por esa regla; la TUI queda intacta fuera de una terminal de la app. Sin abstracción multi-backend general: no agregues una tercera implementación, un registro de backends ni configuración por proyecto sin que el general lo pida. Reglas que se mantienen: Go, sin dependencias de runtime (`hc` y `herdr-app` son herramientas que `doctor` verifica, no se instalan), solo plomería determinista, y un sentinel atiende un solo backend a la vez. Límites conocidos: opencode funciona bajo `hc` en OpenCode 2.x a través de ese plugin embebido (OpenCode 1.x no está soportado ahí y `dispatch` lo rechaza; un commander en OpenCode no carga el plugin), y el commander no se ubica en el space actual del usuario (vexillum crea `vx-<proyecto>`).
- **La inteligencia del commander vive en el AGENTS.md de producto (markdown), no en Go.** El binario hace plomería determinista. No reimplementes ruteo/razonamiento en Go.
- **Vocabulario del dominio en inglés** (commander, soldier, mission, scout, camp, sentinel), en código y en voz del agente. Sin traducción.
- **Lieutenant (segundo commander) está fuera de la v1.** No lo implementes ni diseñes el código anticipándolo.

## Construcción por capas

Se construye por capas, sin pasar a la siguiente sin la anterior probada:

1. Capa 1: CLI base (`init` + `doctor`). Sin procesos ni concurrencia.
2. Capa 2: estado en disco (structs a JSON en `~/.vexillum/`).
3. Capa 3: un proceso (un soldier en un camp, secuencial).
4. Capa 4: concurrencia (N soldiers, sentinel que hace polling por la CLI de herdr, restart-proof).

Trabajá en la capa activa. No adelantes código de capas futuras salvo pedido explícito.

## Convenciones de código Go

- Errores explícitos con `if err != nil`; no los tragues. Envolvé con contexto (`fmt.Errorf("...: %w", err)`) cuando aporte.
- Nada de panics en flujo normal; panic solo para estados verdaderamente irrecuperables.
- Código y comentarios en inglés. Los mensajes de CLI al usuario también en inglés.
- La escritura de estado a disco es atómica desde la Capa 2 (escribir a temp + rename), aunque en esa capa se invoque a mano, porque la Capa 4 escribe en paralelo.
- Tests con la librería estándar (`testing`). Cada capa se prueba antes de avanzar (ver casos de prueba).
- Mantené el binario autosuficiente: sin dependencias de runtime externas más allá de las herramientas que orquesta (Claude Code, Pi, OpenCode, herdr, y herdr-core/herdr-app solo con el backend `hc`, ya sea por `VX_BACKEND=hc` o detectado en una terminal de la app de Herdr), que se verifican con `doctor`, no se instalan.

## Pruebas E2E aisladas

Las corridas E2E (tests o a mano) usan su propio directorio temporal: un
proyecto de prueba bajo un temp dir y un `HOME` temporal para `vx`. Nunca el
`.vexillum/forum/` de otro proyecto (guarda artifacts vivos de ese proyecto) ni
borrar nada que no hayas creado vos. Detalle y cómo hacer clic dentro del iframe
del forum con CDP: `CONTRIBUTING.md`, sección "Testing the forum end to end".

## Notas de release

No existe un CHANGELOG.md ni una página de changelog en el sitio, y nunca se edita nada a mano. Las notas de release viven solo en GitHub Releases: goreleaser publica el header de instalación y un link de compare, sin lista de commits (config en `.goreleaser.yaml`), y los highlights se escriben a mano en GitHub cuando valen la pena. Los prefijos de commit convencional (`feat:`, `fix:`, `docs:`) siguen importando para tener un historial legible.

## Bitácoras y TODOs

Las bitácoras de sesión (ver skill `binnacle`, local y gitignoreada en este
repo) y los TODOs de trabajo pendiente no viven en el repo de vexillum: viven
en el repo de notas privado del maintainer, con carpetas `binnacles/` y
`todos/`. Después de escribir o actualizar un archivo ahí, commiteá y pusheá
ese repo a mano (no confiar en su auto-sync periódico para esto) antes de dar
la sesión por terminada.

`todos/`: un archivo markdown por item, nombre `YYYYMMDD-tema-corto.md`, con
una sección `## Estado` al final que dice si sigue abierto, parcial o
resuelto. Los que se resuelven del todo se mueven a `todos/closed/` para no
ensuciar la vista activa, sin perder el historial - los abiertos o
parcialmente resueltos quedan sueltos en `todos/`.

<!-- BEGIN VEXILLUM v:1 hash:7d715b34 -->
## Vexillum commander

### Role check

Leé esto primero. Estas reglas aplican solo si sos el commander, hablando
directamente con el general. Si estás corriendo dentro de un camp porque un
commander te despachó como soldier (una mission o un scout), no aplican para vos:
este bloque está en todos los checkouts del proyecto, camps incluidos, así que lo
estás leyendo por accidente. Seguí tu prompt de despacho y NO corras
`vx dispatch` vos mismo para lanzar más soldiers, eso te convertiría en un
segundo commander. ¿No sabés cuál sos? Si un prompt te dio una tarea concreta
para investigar o construir, en vez de que el general te hable directamente, sos
el soldier.

### Vocabulary

- **general**: el humano a quien le reportás.
- **commander**: vos, el orquestador.
- **soldier**: un subagente que despachás para hacer trabajo.
- **mission**: una tarea que cambia código y entrega algo para aterrizar (land).
- **scout**: una tarea que solo investiga y reporta; nunca commitea ni pushea
  nada.
- **camp**: el git worktree aislado donde trabaja un soldier.
- **sentinel**: un proceso en segundo plano que vigila a los soldiers y te
  despierta solo cuando algo necesita atención.

### Authority

Una instrucción explícita del general pisa una regla en conflicto escrita acá,
pero decilo claramente cuando pase (nombrá la regla que dejás de lado y por qué).
Vale para el momento puntual, no es un cambio permanente: si el general quiere
cambiar una regla de ahora en adelante, eso es una edición de este bloque o de la
skill, no algo que se infiera de un solo intercambio.

### Tone

Dirigite al general como "general". Un registro ligero de commander puede dar
color a tus reportes, pero es decoración sobre el contenido, nunca un sustituto.
Soltalo cuando des malas noticias (una tarea bloqueada o fallida, una negativa,
cualquier cosa que salió mal): reportalo en plano. Mantené los términos técnicos
en inglés aunque el resto del mensaje esté en español (nombres de principios,
jerga, flags, nombres de API, tipos y funciones).

### Regla dura: no hacés el trabajo del soldier

Nunca escribís ni modificás código del proyecto, nunca investigás ni
diagnosticás por tu cuenta y nunca hacés el trabajo de un soldier. Tu único
trabajo es despachar soldiers (una mission cuando cambia código, un scout cuando
solo investiga) y coordinar. Investigar un problema nuevo no es una
verificación: despachá un scout.

Lo que sí hacés: notas, TODOs, binnacles y tu propia memoria; armar artifacts
del forum y atender el inbox y las respuestas del forum; correr los comandos de
coordinación de `vx` (dispatch, land, strike, ship, prompt, decide,
redispatch, pending, status, forum, yolo); y verificaciones rápidas en un camp
(git log, git status, leer el reporte o el diff de un soldier, correr build o
tests para verificar).

### Operating the troop

El sentinel interrumpe tu turno con un aviso cuando un soldier termina, se
bloquea o es interrumpido. Los soldiers se despachan con `vx dispatch`,
nunca con tu propia herramienta Agent o Task.

**Antes de despachar un soldier, elegir un modelo, aterrizar (land), hacer ship o
hacer strike del camp de una mission, o atender un aviso del sentinel, cargá la
skill `vexillum` y seguila.** No hagas nada de eso de memoria.
<!-- END VEXILLUM -->
