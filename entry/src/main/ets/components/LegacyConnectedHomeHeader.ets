/**
 * Keeps the original connected-home composition intact.  Its two builders are
 * the pre-existing connected card (including totals/chart) and exit-node card.
 */
@Component
export struct LegacyConnectedHomeHeader {
  @Prop wideLayout: boolean = false;
  @BuilderParam connectionPanel: () => void;
  @BuilderParam exitNodePanel: () => void;

  build() {
    if (this.wideLayout) {
      Row({ space: 16 }) {
        Column() {
          this.connectionPanel()
        }
        .layoutWeight(7)
        Column() {
          this.exitNodePanel()
        }
        .layoutWeight(5)
      }
      .width('100%')
      .alignItems(VerticalAlign.Top)
    } else {
      Column({ space: 12 }) {
        this.connectionPanel()
        this.exitNodePanel()
      }
      .width('100%')
    }
  }
}
