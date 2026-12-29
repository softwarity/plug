import { ChangeDetectionStrategy, Component, DOCUMENT, ElementRef, inject, signal } from '@angular/core';
import { MatIconModule } from '@angular/material/icon';

/**
 * A pause button over an animated diagram: what moves for more than five
 * seconds, a reader must be able to stop (WCAG 2.2.2).
 *
 * The diagrams are SVG files animated with SMIL and shown through an <img>,
 * where neither CSS nor a script reaches the animation: what can be switched
 * is the file. So the content is the <picture> the pages already had, whose
 * <source> names a still frame for a reader who asked their system for less
 * motion, and the button turns that same <source> on for everyone (pause) or
 * off (play):
 *
 *   <app-pausable>
 *     <div class="diagram">
 *       <picture>
 *         <source media="(prefers-reduced-motion: reduce)" srcset="still.png" />
 *         <img src="animated.svg" alt="..." />
 *       </picture>
 *     </div>
 *   </app-pausable>
 *
 * Left alone, the <picture> follows the system setting by itself, so that
 * choice is honoured before any script has run. The button sits on this
 * element and not in the diagram, which scrolls sideways on a phone: it stays
 * in the corner.
 */
@Component({
  selector: 'app-pausable',
  imports: [MatIconModule],
  changeDetection: ChangeDetectionStrategy.OnPush,
  template: `<ng-content />
    @if (still()) {
      <button
        type="button"
        class="motion"
        (click)="toggle()"
        [attr.aria-label]="playing() ? 'Pause animation' : 'Play animation'"
        [title]="playing() ? 'Pause' : 'Play'"
      ><mat-icon>{{ playing() ? 'pause' : 'play_arrow' }}</mat-icon></button>
    }`,
  styles: [
    `
      :host {
        display: block;
        position: relative;
      }
      /* Drawn as the copy button of a code block is, in the same corner. */
      .motion {
        position: absolute;
        top: 12px;
        right: 12px;
        display: inline-flex;
        align-items: center;
        justify-content: center;
        width: 30px;
        height: 30px;
        padding: 0;
        border: 1px solid var(--border-color);
        border-radius: 6px;
        background-color: var(--bg-secondary);
        color: var(--text-secondary);
        cursor: pointer;
        opacity: 0.55;
        transition: opacity 0.15s, color 0.15s, border-color 0.15s;
      }
      :host(:hover) .motion,
      .motion:focus-visible {
        opacity: 1;
      }
      .motion:hover {
        color: var(--text-primary);
        border-color: var(--accent-purple);
      }
      .motion mat-icon {
        font-size: 18px;
        width: 18px;
        height: 18px;
      }
    `,
  ],
})
export class PausableComponent {
  private readonly host = inject<ElementRef<HTMLElement>>(ElementRef).nativeElement;

  // Moving, unless the reader asked their system for less motion. The build
  // that renders the pages ahead of time has no reader to ask: it says
  // "moving", and the <picture> shows the right file whatever it said.
  protected readonly playing = signal(
    !inject(DOCUMENT).defaultView?.matchMedia?.('(prefers-reduced-motion: reduce)').matches,
  );
  // False once the still frame turned out to be missing: nothing to pause to.
  protected readonly still = signal(true);

  constructor() {
    // An <img> that fails does not bubble its error, hence the capture. It is
    // registered here, before the <img> inside exists and can fail.
    this.host.addEventListener('error', (e) => this.stillMissing(e), true);
  }

  protected toggle(): void {
    const source = this.host.querySelector('source');
    if (!source) return;
    this.playing.update((playing) => !playing);
    source.media = this.playing() ? 'not all' : 'all';
  }

  // The still frame of the About diagram is a DEPLOY artifact: deploy-doc.yml
  // renders it after the Angular build, so it exists on Pages and nowhere
  // else - not in `ng serve`, not in a local `npm run build`. A <picture> that
  // picked a missing <source> shows a broken image and does NOT fall back on
  // its own. Drop the source and reload the <img>, which then resolves to the
  // animated SVG; with no still frame there is nothing to pause to, so the
  // button goes too. It runs at most once (no source left to remove
  // afterwards), and it also covers the day the render step fails in CI.
  private stillMissing(e: Event): void {
    const img = e.target as HTMLImageElement;
    const source = this.host.querySelector('source');
    if (img.tagName !== 'IMG' || !source) return;
    source.remove();
    img.src = img.getAttribute('src') ?? '';
    this.playing.set(true);
    this.still.set(false);
  }
}
