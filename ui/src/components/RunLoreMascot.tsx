import { useEffect, useMemo, useRef, useState } from 'react';

export type MascotMood = 'ready' | 'investigating' | 'recalled' | 'alert';

interface MascotProps {
  mood?: MascotMood;
  statusLabel?: string;
  interactive?: boolean;
  onClick?: () => void;
}

const GRID_COLS = 28;
const GRID_ROWS = 19;
const OFFSET_X = 6; // centers 16px sprite inside 28 cols
const OFFSET_Y = 2; // centers 15px sprite inside 19 rows

// Base 16x15 body outline mask (eyes inserted dynamically for multi-directional tracking)
// Coordinates of left sclera: x in [3..6], y in [4..7]
// Coordinates of right sclera: x in [9..12], y in [4..7]
const BASE_SPRITE = [
  '....WWWWWWWW....',
  '..WWBBBBBBBBWW..',
  '.WBBBBBBBBBBBBW.',
  '.WBBBBBBBBBBBBW.',
  'WBBBEEBBBBEEBBBW',
  'WBBEEEEBBEEEEBBW',
  'WBBEEEEBBEEEEBBW',
  'WBBBEEBBBBEEBBBW',
  'WBBBBBBBBBBBBBBW',
  'WBBBBBBBBBBBBBBW',
  'WBBBBBBBBBBBBBBW',
  'WBBBBBBBBBBBBBBW',
  'WBBBWBBBBBBWBBBW',
  'WBBW.WBBBBW.WBBW',
  '.WW...WWWW...WW.',
];

const MOOD_PALETTE: Record<
  MascotMood,
  { body: string; outline: string; pupil: string; shimmer: string; badge: string }
> = {
  ready: {
    body: '#e45a2d',
    outline: '#f7f8f8',
    pupil: '#192a6d',
    shimmer: '#e45a2d',
    badge: 'READY · WATCHING CLUSTERS',
  },
  investigating: {
    body: '#5e6ad2',
    outline: '#f7f8f8',
    pupil: '#0c102b',
    shimmer: '#5e6ad2',
    badge: 'ACTIVE · GEMINI REACT LOOP',
  },
  recalled: {
    body: '#27a644',
    outline: '#f7f8f8',
    pupil: '#0a2914',
    shimmer: '#27a644',
    badge: 'RECALLED · KB CACHE HIT',
  },
  alert: {
    body: '#d94848',
    outline: '#f7f8f8',
    pupil: '#2a0909',
    shimmer: '#d94848',
    badge: 'GATE · HUMAN REVIEW',
  },
};

function buildSpriteRows(dx: -1 | 0 | 1, dy: -1 | 0 | 1, blink: boolean): string[] {
  if (blink) {
    return BASE_SPRITE.map((row, y) => {
      if (y === 4 || y === 7) return 'WBBBBBBBBBBBBBBW';
      if (y === 5) return 'WBBPPPPBBPPPPBBW';
      if (y === 6) return 'WBBBBBBBBBBBBBBW';
      return row;
    });
  }

  // Compute 2x2 pupil top-left inside left sclera [3..6, 4..7] & right sclera [9..12, 4..7]
  // Neutral center is col offset +1 (cols 4-5 / 10-11), row offset +1 (rows 5-6).
  const lx0 = Math.min(5, Math.max(3, 4 + dx));
  const rx0 = Math.min(11, Math.max(9, 10 + dx));
  const py0 = dy < 0 ? 4 : dy > 0 ? 6 : 5;

  return BASE_SPRITE.map((row, y) => {
    if (y < 4 || y > 7) return row;
    const chars = row.split('');
    for (let x = 0; x < 16; x++) {
      const inLeftPupil = x >= lx0 && x <= lx0 + 1 && y >= py0 && y <= py0 + 1;
      const inRightPupil = x >= rx0 && x <= rx0 + 1 && y >= py0 && y <= py0 + 1;
      if ((inLeftPupil || inRightPupil) && chars[x] === 'E') {
        chars[x] = 'P';
      }
    }
    return chars.join('');
  });
}

/** Compact inline 16x15 pixel mascot icon used in navbars, Slack cards & orbital hubs. */
export function RunLoreMascotIcon({
  mood = 'ready',
  size = 24,
  trackMouse = false,
  className = '',
}: {
  mood?: MascotMood;
  size?: number;
  trackMouse?: boolean;
  className?: string;
}) {
  const palette = MOOD_PALETTE[mood];
  const svgRef = useRef<SVGSVGElement | null>(null);
  const [gaze, setGaze] = useState<{ dx: -1 | 0 | 1; dy: -1 | 0 | 1; blink: boolean }>({
    dx: 1,
    dy: 0,
    blink: false,
  });

  useEffect(() => {
    if (!trackMouse) return;
    const onMove = (e: MouseEvent) => {
      if (!svgRef.current) return;
      const rect = svgRef.current.getBoundingClientRect();
      const cx = rect.left + rect.width / 2;
      const cy = rect.top + rect.height / 2;
      const vx = e.clientX - cx;
      const vy = e.clientY - cy;
      const dx: -1 | 0 | 1 = vx > 36 ? 1 : vx < -36 ? -1 : 0;
      const dy: -1 | 0 | 1 = vy > 36 ? 1 : vy < -36 ? -1 : 0;
      setGaze((prev) => ({ ...prev, dx, dy }));
    };
    window.addEventListener('mousemove', onMove, { passive: true });
    return () => window.removeEventListener('mousemove', onMove);
  }, [trackMouse]);

  const rows = useMemo(() => buildSpriteRows(gaze.dx, gaze.dy, gaze.blink), [gaze]);

  return (
    <svg
      ref={svgRef}
      width={size}
      height={Math.round((size * 15) / 16)}
      viewBox="0 0 16 15"
      shapeRendering="crispEdges"
      className={className}
      aria-label="Fulcrum Pixel Mascot"
    >
      {rows.map((row, y) =>
        row.split('').map((ch, x) => {
          if (ch === '.') return null;
          const fill =
            ch === 'W' || ch === 'E' ? palette.outline : ch === 'P' ? palette.pupil : palette.body;
          return <rect key={`${x}-${y}`} x={x} y={y} width={1} height={1} fill={fill} />;
        }),
      )}
    </svg>
  );
}

/** Interactive pixel-grid matrix mascot with mouse-tracking pupils, random saccades, and shimmering pixels. */
export function RunLoreMascotMatrix({ mood = 'ready', statusLabel, interactive = true, onClick }: MascotProps) {
  const containerRef = useRef<HTMLButtonElement | null>(null);
  const lastMoveRef = useRef<number>(0);

  const [dx, setDx] = useState<-1 | 0 | 1>(1);
  const [dy, setDy] = useState<-1 | 0 | 1>(0);
  const [blink, setBlink] = useState(false);
  const [manualMoodIdx, setManualMoodIdx] = useState<number | null>(null);
  const [sparkMap, setSparkMap] = useState<Record<string, number>>({});

  const moods: MascotMood[] = ['ready', 'investigating', 'recalled', 'alert'];
  const activeMood = manualMoodIdx !== null ? moods[manualMoodIdx % moods.length] : mood;
  const palette = MOOD_PALETTE[activeMood];

  // Global cursor tracking relative to Lory's SVG center
  useEffect(() => {
    if (!interactive) return;
    const onMove = (e: MouseEvent) => {
      if (!containerRef.current) return;
      lastMoveRef.current = Date.now();
      const rect = containerRef.current.getBoundingClientRect();
      const cx = rect.left + rect.width / 2;
      const cy = rect.top + rect.height / 2;
      const vx = e.clientX - cx;
      const vy = e.clientY - cy;
      setDx(vx > 45 ? 1 : vx < -45 ? -1 : 0);
      setDy(vy > 45 ? 1 : vy < -45 ? -1 : 0);
    };
    window.addEventListener('mousemove', onMove, { passive: true });
    return () => window.removeEventListener('mousemove', onMove);
  }, [interactive]);

  // Random saccades (when cursor is idle) + natural random blinks
  useEffect(() => {
    let saccadeTimeout: ReturnType<typeof setTimeout>;
    let blinkTimeout: ReturnType<typeof setTimeout>;

    const scheduleSaccade = () => {
      const delay = 1400 + Math.floor(Math.random() * 2200);
      saccadeTimeout = setTimeout(() => {
        if (Date.now() - lastMoveRef.current > 1200) {
          const dirs: (-1 | 0 | 1)[] = [-1, 0, 1];
          setDx(dirs[Math.floor(Math.random() * dirs.length)]);
          setDy(dirs[Math.floor(Math.random() * dirs.length)]);
        }
        scheduleSaccade();
      }, delay);
    };

    const scheduleBlink = () => {
      const delay = 2400 + Math.floor(Math.random() * 3000);
      blinkTimeout = setTimeout(() => {
        setBlink(true);
        setTimeout(() => setBlink(false), 140);
        scheduleBlink();
      }, delay);
    };

    scheduleSaccade();
    scheduleBlink();
    return () => {
      clearTimeout(saccadeTimeout);
      clearTimeout(blinkTimeout);
    };
  }, []);

  // Pixelated background matrix shimmer effect
  useEffect(() => {
    const timer = setInterval(() => {
      const next: Record<string, number> = {};
      const count = 14;
      for (let i = 0; i < count; i++) {
        const gx = Math.floor(Math.random() * GRID_COLS);
        const gy = Math.floor(Math.random() * GRID_ROWS);
        next[`${gx}-${gy}`] = 0.08 + Math.random() * 0.22;
      }
      setSparkMap(next);
    }, 360);
    return () => clearInterval(timer);
  }, []);

  const spriteRows = useMemo(() => buildSpriteRows(dx, dy, blink), [dx, dy, blink]);
  const cell = 12;
  const width = GRID_COLS * cell;
  const height = GRID_ROWS * cell;

  const handleInteraction = () => {
    if (!interactive) return;
    setBlink(true);
    setTimeout(() => setBlink(false), 120);
    setManualMoodIdx((prev) => (prev === null ? 1 : (prev + 1) % moods.length));
    onClick?.();
  };

  return (
    <button
      ref={containerRef}
      type="button"
      onClick={handleInteraction}
      title="Lory tracks your cursor — click to switch SRE modes"
      className="group relative w-full overflow-hidden rounded-[12px] border border-[#23252a] bg-[#010102] p-0 text-left transition hover:border-[#34343a] focus:outline-none focus:ring-2 focus:ring-[#5e69d1]/50"
    >
      <svg
        width="100%"
        viewBox={`0 0 ${width} ${height}`}
        shapeRendering="crispEdges"
        className="block w-full"
        role="img"
        aria-label={`Fulcrum Mascot — ${palette.badge}`}
      >
        <rect width={width} height={height} fill="#040406" />

        {Array.from({ length: GRID_ROWS }).map((_, gy) =>
          Array.from({ length: GRID_COLS }).map((__, gx) => {
            const sy = gy - OFFSET_Y;
            const sx = gx - OFFSET_X;
            const ch =
              sy >= 0 && sy < spriteRows.length && sx >= 0 && sx < spriteRows[sy].length
                ? spriteRows[sy][sx]
                : '.';

            if (ch === '.') {
              const spark = sparkMap[`${gx}-${gy}`];
              return (
                <rect
                  key={`${gx}-${gy}`}
                  x={gx * cell + 0.5}
                  y={gy * cell + 0.5}
                  width={cell - 1}
                  height={cell - 1}
                  fill={spark ? palette.shimmer : '#090a0d'}
                  fillOpacity={spark ?? 1}
                />
              );
            }

            let fill = palette.body;
            let fillOpacity = 1;
            if (ch === 'W' || ch === 'E') fill = palette.outline;
            else if (ch === 'P') fill = palette.pupil;
            else if ((gx + gy) % 5 === 0 && sparkMap[`${gx}-${gy}`]) {
              // subtle pixel-dither texture across body
              fillOpacity = 0.88;
            }

            return (
              <rect
                key={`${gx}-${gy}`}
                x={gx * cell + 0.5}
                y={gy * cell + 0.5}
                width={cell - 1}
                height={cell - 1}
                fill={fill}
                fillOpacity={fillOpacity}
              />
            );
          }),
        )}
      </svg>

      <div className="flex items-center justify-between border-t border-[#23252a] bg-[#0f1011] px-3 py-1.5 text-[10px]">
        <span className="font-mono tracking-wider text-[#d0d6e0]">
          {statusLabel ?? palette.badge}
        </span>
        <span className="text-[#62666d]">Lory · mouse-tracked</span>
      </div>
    </button>
  );
}
