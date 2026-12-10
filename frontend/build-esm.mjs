import { createRequire } from "node:module";
import path from "node:path";
import { fileURLToPath } from "node:url";

const __dirname = path.dirname(fileURLToPath(import.meta.url));
const rootDir = path.resolve(__dirname, "..");
const require = createRequire(import.meta.url);

function loadEsbuild() {
  const searchPaths = [
    rootDir,
    __dirname,
  ];
  for (const base of searchPaths) {
    try {
      const resolved = require.resolve("esbuild", { paths: [base] });
      return require(resolved);
    } catch {
      // Try next path.
    }
  }
  return require("esbuild");
}

// Only the public runtime surface of UI contract 1 that this plugin uses.
// Keep this list minimal: an import of anything else fails the build.
const RUNTIME_EXPORTS = {
  react: [
    "Children",
    "Component",
    "Fragment",
    "Profiler",
    "PureComponent",
    "StrictMode",
    "Suspense",
    "act",
    "cache",
    "cloneElement",
    "createContext",
    "createElement",
    "createRef",
    "forwardRef",
    "isValidElement",
    "lazy",
    "memo",
    "startTransition",
    "use",
    "useActionState",
    "useCallback",
    "useContext",
    "useDebugValue",
    "useDeferredValue",
    "useEffect",
    "useId",
    "useImperativeHandle",
    "useInsertionEffect",
    "useLayoutEffect",
    "useMemo",
    "useOptimistic",
    "useReducer",
    "useRef",
    "useState",
    "useSyncExternalStore",
    "useTransition",
    "version",
  ],
  "react/jsx-runtime": ["Fragment", "jsx", "jsxs", "jsxDEV"],
  "@urmail/ui": [
    "Badge",
    "badgeVariants",
    "Button",
    "buttonVariants",
    "Card",
    "CardHeader",
    "CardFooter",
    "CardTitle",
    "CardAction",
    "CardDescription",
    "CardContent",
    "Checkbox",
    "DateTimePicker",
    "Dialog",
    "DialogClose",
    "DialogContent",
    "DialogDescription",
    "DialogFooter",
    "DialogHeader",
    "DialogOverlay",
    "DialogPortal",
    "DialogTitle",
    "DialogTrigger",
    "DropdownMenu",
    "DropdownMenuPortal",
    "DropdownMenuTrigger",
    "DropdownMenuContent",
    "DropdownMenuGroup",
    "DropdownMenuLabel",
    "DropdownMenuItem",
    "DropdownMenuCheckboxItem",
    "DropdownMenuRadioGroup",
    "DropdownMenuRadioItem",
    "DropdownMenuSeparator",
    "DropdownMenuShortcut",
    "DropdownMenuSub",
    "DropdownMenuSubTrigger",
    "DropdownMenuSubContent",
    "EmptyState",
    "Input",
    "NoticeDialog",
    "Select",
    "SelectContent",
    "SelectGroup",
    "SelectItem",
    "SelectLabel",
    "SelectScrollDownButton",
    "SelectScrollUpButton",
    "SelectSeparator",
    "SelectTrigger",
    "SelectValue",
    "Sheet",
    "SheetTrigger",
    "SheetClose",
    "SheetContent",
    "SheetHeader",
    "SheetFooter",
    "SheetTitle",
    "SheetDescription",
    "Skeleton",
    "Switch",
    "Table",
    "TableHeader",
    "TableBody",
    "TableFooter",
    "TableHead",
    "TableRow",
    "TableCell",
    "TableCaption",
    "ToastProvider",
    "useToast",
    "Tooltip",
    "TooltipTrigger",
    "TooltipContent",
    "TooltipProvider",
    "ExtensionErrorBoundary",
    "Region",
  ],
};

function urmailRuntimeExternalsPlugin() {
  const filter = /^(react|react\/jsx-runtime|@urmail\/ui)$/;
  const namespace = "urmail-runtime-externals";

  return {
    name: namespace,
    setup(build) {
      build.onResolve({ filter }, (args) => ({
        path: args.path,
        namespace,
      }));

      build.onLoad({ filter: /.*/, namespace }, (args) => {
        const id = args.path;
        const exportsList = RUNTIME_EXPORTS[id] ?? [];
        const lines = [
          `const mod = (globalThis.__URMAIL_RUNTIME__ && globalThis.__URMAIL_RUNTIME__[${JSON.stringify(id)}]) || {};`,
          `export default mod.default ?? mod;`,
          ...exportsList.map((name) => `export const ${name} = mod.${name};`),
        ];
        return {
          contents: lines.join("\n"),
          loader: "js",
        };
      });
    },
  };
}

const esbuild = loadEsbuild();

await esbuild.build({
  entryPoints: [path.resolve(__dirname, "src/index.tsx")],
  bundle: true,
  format: "esm",
  platform: "browser",
  target: "es2022",
  jsx: "automatic",
  minify: true,
  outfile: path.resolve(rootDir, "dist/index.mjs"),
  plugins: [urmailRuntimeExternalsPlugin()],
});
