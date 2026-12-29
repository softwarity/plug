import {
  AfterViewInit,
  ChangeDetectionStrategy,
  Component,
  ElementRef,
  input,
  signal,
  viewChild,
} from '@angular/core';
import { MatIconModule } from '@angular/material/icon';
import { Prism } from '../prism';

/**
 * Renders a syntax-highlighted code block with Prism (Catppuccin Mocha theme),
 * with a one-click copy button in the top-right corner.
 *
 * Code is passed through `<ng-content>` so multi-line formatting in the source
 * template is preserved verbatim. Highlighting runs once, after the view init.
 *
 *   <app-code lang="bash">docker run ...</app-code>
 *   <app-code lang="ts">const x = 1;</app-code>
 */
@Component({
  selector: 'app-code',
  imports: [MatIconModule],
  changeDetection: ChangeDetectionStrategy.OnPush,
  template: `<div class="wrap"><pre [class]="'language-' + lang()"><code #codeEl [class]="'language-' + lang()"><ng-content /></code></pre><button
        type="button"
        class="copy"
        [class.done]="copied()"
        [class.failed]="failed()"
        (click)="copy()"
        [attr.aria-label]="copied() ? 'Copied' : 'Copy to clipboard'"
        title="Copy"
      ><mat-icon>{{ copied() ? 'check' : failed() ? 'error_outline' : 'content_copy' }}</mat-icon></button><span class="sr-only" role="status">{{ copied() ? 'Copied' : failed() ? 'Copy failed' : '' }}</span></div>`,
  styles: [
    `
      :host {
        display: block;
        margin: 0 0 16px 0;
      }
      .wrap {
        position: relative;
      }
      .copy {
        position: absolute;
        top: 8px;
        right: 8px;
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
      .wrap:hover .copy,
      .copy:focus-visible {
        opacity: 1;
      }
      .copy:hover {
        color: var(--text-primary);
        border-color: var(--accent-purple);
      }
      .copy.done {
        opacity: 1;
        color: var(--accent-green);
        border-color: var(--accent-green);
      }
      .copy.failed {
        opacity: 1;
        color: var(--accent-red);
        border-color: var(--accent-red);
      }
      .copy mat-icon {
        font-size: 18px;
        width: 18px;
        height: 18px;
      }
    `,
  ],
})
export class CodeComponent implements AfterViewInit {
  readonly lang = input('ts');

  readonly copied = signal(false);
  readonly failed = signal(false);

  private readonly codeEl = viewChild.required<ElementRef<HTMLElement>>('codeEl');

  ngAfterViewInit(): void {
    Prism.highlightElement(this.codeEl().nativeElement);
  }

  // The result is shown on the button for a moment, and said: the icon alone
  // tells a screen reader nothing, so the same word goes to the role="status"
  // region beside the button (WCAG 4.1.3). A refusal is a result too, a denied
  // permission or no clipboard at all: it used to pass in silence.
  copy(): void {
    const text = this.codeEl().nativeElement.textContent ?? '';
    const show = (result: typeof this.copied) => {
      result.set(true);
      setTimeout(() => result.set(false), 1500);
    };
    void (navigator.clipboard?.writeText(text) ?? Promise.reject(new Error('no clipboard'))).then(
      () => show(this.copied),
      () => show(this.failed),
    );
  }
}
