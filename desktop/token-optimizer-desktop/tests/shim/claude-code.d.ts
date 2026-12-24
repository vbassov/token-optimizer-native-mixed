// A permissive stand-in for the declarations the claude CLI writes at run time
// (.claude-plugin/types/claude-code/index.d.ts), used only by
// `npm run typecheck:hooks` so CI can check hooks/ and src/*.tsx, which need
// them. Everything the engine provides is `any` here, except the state atoms,
// which are typed from types/index.d.ts (it augments PluginState) because the
// hooks module's reads and updates depend on them. What this check proves is
// the mod's own code: imports, argument and return types between hooks/ and
// src/, null handling, JSX shape. It does not prove the engine API: the real
// declarations are checked by `npm run typecheck:engine`, locally.
declare module 'claude-code' {
  // Only what the type inference of the hooks module needs is spelled out
  // (a generic helper infers its result from a `null` fallback, so a bare
  // `any` result would read as `never`); the rest of `$` is `any`.
  export interface EngineInterface {
    session: { usage(): Promise<{ startedAt?: number; cost?: { usd?: number | null }; [key: string]: any } | null>; [key: string]: any }
    fs: { stat(path: string): Promise<{ kind: string; size: number; mtimeMs: number }>; [key: string]: any }
    [key: string]: any
  }
  export interface On {
    (
      event: 'ui.render',
      options: any,
      handler: ($: EngineInterface, e: any, next: (e: any) => Promise<{ type?: string } | null>) => any,
    ): void
    (event: 'prompt.attachment', options: any, handler: ($: EngineInterface, e: any, next: (e: any) => any) => any): void
    (event: string, handler: ($: EngineInterface, e: any, next: (e: any) => any) => any): void
  }
  export type Register = (on: On) => void
  export type Elements = Record<string, any>

  export interface PluginState {}
  export interface Atom<T> {
    readonly __value?: T
  }
  export function atom<P extends keyof PluginState, K extends keyof PluginState[P]>(
    key: { readonly plugin: P; readonly key: K },
    initial: PluginState[P][K],
  ): Atom<PluginState[P][K]>
  export function read<T>($: any, state: Atom<T>): Promise<T>
  export function update<T>($: any, state: Atom<T>, change: (current: T) => T): Promise<void>
}

declare function h(...args: any[]): any
declare const Fragment: any
declare const Box: any
declare const Text: any
declare const Svg: any
declare const Button: any

declare namespace JSX {
  type Element = any
  interface IntrinsicElements {
    [name: string]: any
  }
}
